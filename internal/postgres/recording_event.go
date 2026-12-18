package postgres

import (
	"context"
	"database/sql"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/recordingqueue"
	"time"
)

type RecordingEventStore struct {
	db        *sql.DB
	sources   bool
	liveLease bool
	ready     func(context.Context, string) (bool, error)
}

func NewRecordingEventStore(db *sql.DB, sources bool) *RecordingEventStore {
	return &RecordingEventStore{db: db, sources: sources}
}
func NewLiveEventStore(db *sql.DB) *RecordingEventStore {
	return &RecordingEventStore{db: db, liveLease: true}
}
func (s *RecordingEventStore) runningSeconds(e recordingqueue.Event) int {
	if s.liveLease && e.Lane == "live" {
		return int(recordingqueue.LiveLease / time.Second)
	}
	return 120
}
func (s *RecordingEventStore) workReady(ctx context.Context, lane string) (bool, error) {
	return s.queryReady(ctx, s.db, lane)
}
func (s *RecordingEventStore) queryReady(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, lane string) (bool, error) {
	var media, exhausted string
	switch lane {
	case "live":
		media = `EXISTS (` + liveRepairCandidate + `) OR EXISTS (` + liveCoverWakeCandidate + `) OR EXISTS (` + livePreviewWakeCandidate + `) OR EXISTS (` + livePreviewBootstrapCandidate + `)`
		exhausted = `EXISTS (SELECT 1 FROM recording_live_covers WHERE state='processing' AND attempts=3 AND claimed_until<=now())`
	case "processing":
		media = `EXISTS (` + packageWakeCandidate + `)`
		exhausted = `EXISTS (SELECT 1 FROM recording_packages WHERE state='validating' AND validation_attempts=3 AND claimed_until<=now())`
		if s.sources {
			media += ` OR EXISTS (` + sourceWakeCandidate + `)`
			exhausted += ` OR EXISTS (SELECT 1 FROM recording_sources WHERE state IN ('finalizing','queued','processing') AND processing_attempts=3 AND claimed_until<=now())`
		}
	case "preview":
		media = `EXISTS (` + audioWakeCandidate + `) OR EXISTS (` + coverWakeCandidate + `) OR EXISTS (` + previewWakeCandidate + `)`
		exhausted = `EXISTS (SELECT 1 FROM recording_audio WHERE state='processing' AND attempts=3 AND claimed_until<=now())
 OR EXISTS (SELECT 1 FROM recording_covers WHERE state='processing' AND attempts=3 AND claimed_until<=now())
 OR EXISTS (SELECT 1 FROM recording_packages WHERE preview_state='processing' AND preview_attempts=3 AND preview_claimed_until<=now())`
	default:
		return false, assets.ErrInvalidInput
	}
	query := `SELECT 1 WHERE (` + media + `) AND EXISTS (` + backgroundSlotCandidate + `) OR (` + exhausted + `)`
	if lane == "live" {
		query += ` OR EXISTS (` + liveWakeCandidate + `)`
	}
	var ready bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (`+query+`)`).Scan(&ready)
	return ready, err
}
func (s *RecordingEventStore) ClaimDispatch(ctx context.Context) (recordingqueue.Event, bool, error) {
	var event recordingqueue.Event
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return event, false, err
	}
	defer tx.Rollback()
	// The advisory lock serializes dispatch for every lane. A frozen API
	// must not keep it indefinitely, either in a query or between queries.
	if _, err = tx.ExecContext(ctx, `SELECT set_config('idle_in_transaction_session_timeout','5s',true),set_config('statement_timeout','10s',true)`); err != nil {
		return event, false, err
	}
	// Admission is separate from media slots: it never reserves a slot ahead of a claim.
	var locked bool
	if err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('recording-event-dispatch',0))`).Scan(&locked); err != nil || !locked {
		return event, false, err
	}
	var occupied int
	if err = tx.QueryRowContext(ctx, `SELECT GREATEST((SELECT count(*) FROM recording_event_wakes WHERE state<>'idle' AND lease_until>now()),(SELECT count(*) FROM recording_processing_slots WHERE leased_until>now()))`).Scan(&occupied); err != nil || occupied >= 2 {
		return event, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT lane,generation FROM recording_event_wakes WHERE (state='idle' OR lease_until<=now()) AND next_check_at<=now()
 AND (lane='live' OR NOT `+broadcastDemand+` OR NOT EXISTS (
 SELECT 1 FROM recording_event_wakes other WHERE other.lane<>'live'
 AND other.state<>'idle' AND other.lease_until>now()))
 ORDER BY CASE WHEN lane='live' THEN 0 ELSE 1 END,last_dispatch_at NULLS FIRST,lane`)
	if err != nil {
		return event, false, err
	}
	var candidates []recordingqueue.Event
	for rows.Next() {
		var e recordingqueue.Event
		if err = rows.Scan(&e.Lane, &e.Generation); err != nil {
			rows.Close()
			return event, false, err
		}
		candidates = append(candidates, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return event, false, err
	}
	for _, e := range candidates {
		var ready bool
		if s.ready != nil {
			ready, err = s.ready(ctx, e.Lane)
		} else {
			ready, err = s.queryReady(ctx, tx, e.Lane)
		}
		if err != nil {
			return event, false, err
		}
		if !ready {
			// Timed retries and lost leases become eligible without waiting for hourly maintenance.
			if _, err = tx.ExecContext(ctx, `UPDATE recording_event_wakes SET next_check_at=now()+interval '10 seconds' WHERE lane=$1 AND generation=$2`, e.Lane, e.Generation); err != nil {
				return event, false, err
			}
			continue
		}
		e.Type = "asset.recording.wake.v1"
		e.Version = 1
		e.Token = newStoreID()
		// Each dispatch gets a new generation; committed work remains in its authority table.
		r, err := tx.ExecContext(ctx, `UPDATE recording_event_wakes SET state='dispatching',token=$3,generation=generation+1,dispatch_generation=generation+1,lease_until=now()+interval '2 minutes',last_dispatch_at=now() WHERE lane=$1 AND generation=$2 AND (state='idle' OR lease_until<=now())`, e.Lane, e.Generation, e.Token)
		if err != nil {
			return event, false, err
		}
		n, _ := r.RowsAffected()
		if n == 0 {
			continue
		}
		if err = tx.Commit(); err != nil {
			return event, false, err
		}
		e.Generation++
		return e, true, nil
	}
	return event, false, tx.Commit()
}
func (s *RecordingEventStore) Sent(ctx context.Context, e recordingqueue.Event) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recording_event_wakes SET state='queued' WHERE lane=$1 AND token=$2 AND dispatch_generation=$3 AND state='dispatching'`, e.Lane, e.Token, e.Generation)
	return err
}
func (s *RecordingEventStore) SendFailed(ctx context.Context, e recordingqueue.Event) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recording_event_wakes SET state='idle',token=NULL,dispatch_generation=NULL,lease_until=NULL,next_check_at=now()+interval '15 seconds' WHERE lane=$1 AND token=$2 AND dispatch_generation=$3 AND state='dispatching'`, e.Lane, e.Token, e.Generation)
	return err
}

// Check the database clock after acquiring the row lock. A waiter must not
// resurrect a lease that expired while a different transaction owned the row.
const lockedWake = `WITH w AS MATERIALIZED (
 SELECT lane,lease_until FROM recording_event_wakes WHERE lane=$1 AND token=$2 AND dispatch_generation=$3 AND `
const activeWake = ` FOR UPDATE) UPDATE recording_event_wakes a SET `
const unexpiredWake = ` FROM w WHERE a.lane=w.lane AND w.lease_until>clock_timestamp()`

func (s *RecordingEventStore) Begin(ctx context.Context, e recordingqueue.Event) (bool, error) {
	r, err := s.db.ExecContext(ctx, lockedWake+`state IN ('dispatching','queued')`+activeWake+`state='running',lease_until=clock_timestamp()+make_interval(secs=>$4)`+unexpiredWake, e.Lane, e.Token, e.Generation, s.runningSeconds(e))
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
func (s *RecordingEventStore) Renew(ctx context.Context, e recordingqueue.Event) error {
	r, err := s.db.ExecContext(ctx, lockedWake+`state='running'`+activeWake+`lease_until=clock_timestamp()+make_interval(secs=>$4)`+unexpiredWake, e.Lane, e.Token, e.Generation, s.runningSeconds(e))
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return assets.ErrConflict
	}
	return nil
}
func (s *RecordingEventStore) Finish(ctx context.Context, e recordingqueue.Event, success bool) error {
	delay := time.Duration(0)
	if !success {
		delay = 15 * time.Second
	}
	r, err := s.db.ExecContext(ctx, lockedWake+`state='running'`+activeWake+`state='idle',token=NULL,dispatch_generation=NULL,lease_until=NULL,next_check_at=clock_timestamp()+$4::interval`+unexpiredWake, e.Lane, e.Token, e.Generation, delay.String())
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return assets.ErrConflict
	}
	return nil
}
func (s *RecordingEventStore) Sweep(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recording_event_wakes SET next_check_at=LEAST(next_check_at,now()) WHERE state='idle' OR lease_until<=now()`)
	return err
}

var _ recordingqueue.Repository = (*RecordingEventStore)(nil)
