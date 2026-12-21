package postgres

import (
	"context"
	"database/sql"
	"errors"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/recordingqueue"
	"time"
)

type liveOwner struct{ event recordingqueue.Event }

func NewEventLiveStore(db *sql.DB, e recordingqueue.Event) *RecordingCaptureStore {
	return &RecordingCaptureStore{db: db, liveOwner: &liveOwner{event: e}}
}
func (s *RecordingCaptureStore) LiveHeartbeatInterval() time.Duration {
	if s.liveOwner != nil {
		return recordingqueue.LiveHeartbeatInterval
	}
	return 30 * time.Second
}

const liveAuthority = `SELECT lease_until FROM recording_event_wakes WHERE lane='live' AND state='running' AND token=$1 AND dispatch_generation=$2`

func (s *RecordingCaptureStore) checkLiveOwner(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	e := s.liveOwner.event
	if e.Lane != "live" {
		return assets.ErrConflict
	}
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(`+liveAuthority+` AND lease_until>clock_timestamp())`, e.Token, e.Generation).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return assets.ErrConflict
	}
	return nil
}
func (s *RecordingCaptureStore) boundLiveTx(ctx context.Context, tx *sql.Tx) error {
	return s.boundLiveTxFor(ctx, tx, false)
}

func (s *RecordingCaptureStore) boundLiveTxFor(ctx context.Context, tx *sql.Tx, admission bool) error {
	return s.liveOwner.boundTx(ctx, tx, admission)
}

func (o *liveOwner) boundTx(ctx context.Context, tx *sql.Tx, admission bool) error {
	if o == nil {
		return nil
	}
	lockTimeout := "3s"
	if admission {
		lockTimeout = "1s"
	}
	_, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout',$1,true),set_config('idle_in_transaction_session_timeout','5s',true),set_config('statement_timeout','5s',true)`, lockTimeout)
	return err
}

func (o *liveOwner) lock(ctx context.Context, tx *sql.Tx) (time.Time, error) {
	e := o.event
	if e.Lane != "live" {
		return time.Time{}, assets.ErrConflict
	}
	var until time.Time
	err := tx.QueryRowContext(ctx, `WITH w AS MATERIALIZED (`+liveAuthority+` FOR SHARE)
 SELECT lease_until FROM w WHERE lease_until>clock_timestamp()`, e.Token, e.Generation).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, assets.ErrConflict
	}
	return until, err
}

// Fence after all media changes, with the wake locked until commit. No provider
// calls occur here. Repair slots have their own independent background leases.
func (s *RecordingCaptureStore) fenceLiveTx(ctx context.Context, tx *sql.Tx, id string, originalDeadline time.Time) error {
	if s.liveOwner == nil {
		return checkLiveDeadline(ctx, tx, originalDeadline)
	}
	until, err := s.liveOwner.lock(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `WITH limited AS (
 UPDATE recording_live SET claimed_until=$2 WHERE capture_id=$1 AND claimed_until>$2 RETURNING claim_id)
 UPDATE recording_processing_slots SET leased_until=LEAST(leased_until,$2)
 WHERE claim_id IN(SELECT claim_id FROM limited)`, id, until)
	if err != nil {
		return err
	}
	if !originalDeadline.IsZero() && originalDeadline.Before(until) {
		until = originalDeadline
	}
	return checkLiveDeadline(ctx, tx, until)
}

func checkLiveDeadline(ctx context.Context, tx *sql.Tx, until time.Time) error {
	if until.IsZero() {
		return nil
	}
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()<$1::timestamptz`, until).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return assets.ErrConflict
	}
	return nil
}

// CheckLivePublication separates DB authority from the subsequent conditional
// object write. Already in-flight writes remain subject to storage CAS.
func (s *RecordingCaptureStore) CheckLivePublication(ctx context.Context, c RecordingLiveClaim, revision int64) error {
	return s.checkLiveWrite(ctx, c, revision, "")
}

func (s *RecordingCaptureStore) CheckLiveRepair(ctx context.Context, r LiveRepair) error {
	if r.Rendition == "" {
		return assets.ErrInvalidInput
	}
	return s.checkLiveWrite(ctx, r.RecordingLiveClaim, r.Snapshot.Revision, r.Rendition)
}

// Avoid loading all prior segments three extra times per published segment.
// Each preflight is a single read snapshot. Mutations still take the normal
// owner/capture/live/slot locks and validate the wake again at commit.
func (s *RecordingCaptureStore) checkLiveWrite(ctx context.Context, c RecordingLiveClaim, revision int64, rendition string) error {
	if s.liveOwner == nil {
		return ctx.Err()
	}
	e := s.liveOwner.event
	if e.Lane != "live" {
		return assets.ErrConflict
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var ok bool
	err := s.db.QueryRowContext(check, `SELECT EXISTS(SELECT 1
 FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id
 JOIN recording_processing_slots s ON s.claim_id=$4
 WHERE c.id=$3 AND l.revision=$5 AND c.terminal_at IS NULL AND c.expires_at>clock_timestamp()
 AND c.state IN ('uploading','freezing','validating','ready') AND NOT (`+capturePackageTerminal+`)
 AND NOT EXISTS(SELECT 1 FROM recording_deletions d WHERE d.recording_id=c.recording_id)
 AND s.leased_until>clock_timestamp()
 AND (($6='' AND s.job_id='live:'||c.id AND l.claim_id=$4 AND l.claimed_until>clock_timestamp())
 OR ($6<>'' AND s.job_id='repair:'||c.id AND EXISTS(SELECT 1 FROM recording_live_repairs r
 WHERE r.capture_id=c.id AND r.sequence=$7 AND r.rendition=$6 AND r.claim_id=$4 AND r.next_attempt_at>clock_timestamp())))
 AND EXISTS(`+liveAuthority+` AND lease_until>clock_timestamp()))`,
		e.Token, e.Generation, c.Capture.ID, c.ClaimID, revision, rendition, c.Sequence).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return assets.ErrConflict
	}
	return nil
}
