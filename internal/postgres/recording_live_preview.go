package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/recordingqueue"
)

type RecordingLivePreviewClaim struct {
	CaptureID, ClaimID, VTT string
	Completed, Last         int
	Timeline                []assets.RecordingLiveSegment
	Objects                 []assets.RecordingPackageObject
}

// Already claimed validation owns its slot; only waiting work preempts optional media.
const previewWorkWaiting = `NOT EXISTS(SELECT 1 FROM recording_packages WHERE state IN ('freezing','validating') AND validation_attempts<3 AND next_attempt_at<=now() AND (claimed_until IS NULL OR claimed_until<=now())) AND NOT EXISTS(SELECT 1 FROM recording_sources WHERE state IN ('finalizing','queued','processing') AND processing_attempts<3 AND retry_until>now() AND (claimed_until IS NULL OR claimed_until<=now())) AND NOT EXISTS(` + liveCandidates + `)`

const livePreviewAlive = `cap.terminal_at IS NULL AND NOT EXISTS(SELECT 1 FROM recording_deletions d WHERE d.recording_id=cap.recording_id) AND (cap.state IN ('uploading','freezing','validating') AND cap.expires_at>clock_timestamp() OR cap.state='ready' AND EXISTS(SELECT 1 FROM recording_packages p WHERE p.id=cap.package_id AND p.state='ready' AND p.media_expires_at>clock_timestamp()))`

func (s *RecordingPackageStore) ClaimLivePreview(ctx context.Context) (RecordingLivePreviewClaim, error) {
	var c RecordingLivePreviewClaim
	if _, err := s.db.ExecContext(ctx, `INSERT INTO recording_live_previews(capture_id) `+livePreviewBootstrapCandidate+` ORDER BY cap.created_at LIMIT 20 ON CONFLICT DO NOTHING`); err != nil {
		return c, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	if err := s.livePreviewOwner.boundTx(ctx, tx, true); err != nil {
		return c, err
	}
	var slot int
	err = tx.QueryRowContext(ctx, claimBackgroundSlot).Scan(&slot)
	if errors.Is(err, sql.ErrNoRows) {
		return c, assets.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, livePreviewWakeCandidate+` FOR UPDATE OF p SKIP LOCKED LIMIT 1`).Scan(&c.CaptureID, &c.Completed, &c.VTT, &c.Last, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, assets.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	// VOD claims lock this same progress row. Recheck readiness in a fresh
	// statement after the lock, rather than using the admission query's snapshot.
	var vodReady bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_captures cap JOIN recording_packages p ON p.id=cap.package_id WHERE cap.id=$1 AND p.state='ready')`, c.CaptureID).Scan(&vodReady); err != nil {
		return c, err
	}
	if vodReady {
		return c, assets.ErrNotFound
	}
	if err = json.Unmarshal(raw, &c.Timeline); err != nil {
		return c, err
	}
	if c.Last < 0 || c.Last >= len(c.Timeline) {
		return c, assets.ErrInvalidUpload
	}
	c.Timeline = c.Timeline[:c.Last+1]
	rows, err := tx.QueryContext(ctx, `SELECT path,size_bytes,sha256 FROM recording_capture_objects WHERE capture_id=$1 AND state='verified' AND (path='480p/init.mp4' OR path LIKE '480p/seg-%.m4s')`, c.CaptureID)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var o assets.RecordingPackageObject
		if err = rows.Scan(&o.Path, &o.SizeBytes, &o.SHA256); err != nil {
			rows.Close()
			return c, err
		}
		c.Objects = append(c.Objects, o)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return c, err
	}
	c.ClaimID = newStoreID()
	if _, err = tx.ExecContext(ctx, `UPDATE recording_live_previews SET claim_id=$2,claimed_until=now()+interval '2 minutes' WHERE capture_id=$1`, c.CaptureID, c.ClaimID); err != nil {
		return c, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE recording_processing_slots SET job_id='preview:'||$2,claim_id=$3,leased_until=now()+interval '2 minutes' WHERE slot=$1`, slot, c.CaptureID, c.ClaimID); err != nil {
		return c, err
	}
	if s.livePreviewOwner != nil {
		if _, err = s.livePreviewOwner.lock(ctx, tx); err != nil {
			return c, err
		}
	}
	return c, tx.Commit()
}

func (s *RecordingPackageStore) WithLivePreviewOwner(event recordingqueue.Event) *RecordingPackageStore {
	s.livePreviewOwner = &liveOwner{event: event}
	return s
}

// Read without locks during provider I/O. Session workers have no wake. Use
// elapsed DB time instead of assuming clocks on the two hosts are identical.
func (s *RecordingPackageStore) livePreviewDeadline(ctx context.Context, c RecordingLivePreviewClaim) (time.Time, error) {
	var token, generation any
	if s.livePreviewOwner != nil {
		e := s.livePreviewOwner.event
		if e.Lane != "live" {
			return time.Time{}, assets.ErrConflict
		}
		token, generation = e.Token, e.Generation
	}
	started := time.Now()
	var deadline, now time.Time
	err := s.db.QueryRowContext(ctx, `SELECT LEAST(s.leased_until,p.claimed_until,w.lease_until),clock_timestamp()
 FROM recording_live_previews p JOIN recording_captures cap ON cap.id=p.capture_id
 JOIN recording_processing_slots s ON s.claim_id=p.claim_id AND s.job_id='preview:'||p.capture_id
 CROSS JOIN (`+liveAuthority+` UNION ALL SELECT NULL::timestamptz WHERE $1::text IS NULL) w
 WHERE p.capture_id=$3 AND p.claim_id=$4 AND p.claimed_until IS NOT NULL AND s.leased_until IS NOT NULL
 AND `+livePreviewAlive, token, generation, c.CaptureID, c.ClaimID).Scan(&deadline, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, assets.ErrConflict
	}
	if err != nil {
		return time.Time{}, err
	}
	until := started.Add(deadline.Sub(now))
	if !time.Now().Before(until) {
		return time.Time{}, assets.ErrConflict
	}
	return until, nil
}

func (s *RecordingPackageStore) CheckLivePreviewPublication(ctx context.Context, c RecordingLivePreviewClaim) error {
	_, err := s.livePreviewDeadline(ctx, c)
	return err
}

func (s *RecordingPackageStore) FinishLivePreview(ctx context.Context, c RecordingLivePreviewClaim, vtt string, publish func(context.Context) error) error {
	ready := publish != nil
	if ready {
		until, err := s.livePreviewDeadline(ctx, c)
		if err != nil {
			return err
		}
		publication, cancel := context.WithDeadline(ctx, until)
		err = publish(publication)
		cancel()
		if err != nil {
			return err
		}
		if !time.Now().Before(until) {
			return assets.ErrConflict
		}
	}

	// Lock slot then progress only after I/O. A replacement or expired lease
	// must reject the old result, even if the callback ignored cancellation.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.livePreviewOwner.boundTx(ctx, tx, false); err != nil {
		return err
	}
	var slot int
	var until time.Time
	err = tx.QueryRowContext(ctx, `WITH slot AS MATERIALIZED (
 SELECT slot,claim_id,leased_until FROM recording_processing_slots
 WHERE job_id='preview:'||$1 AND claim_id=$2 AND leased_until IS NOT NULL FOR UPDATE
 ), held AS MATERIALIZED (
 SELECT s.slot,LEAST(s.leased_until,p.claimed_until) AS deadline FROM slot s
 JOIN recording_live_previews p ON p.claim_id=s.claim_id JOIN recording_captures cap ON cap.id=p.capture_id
 WHERE p.capture_id=$1 AND p.claimed_until IS NOT NULL AND `+livePreviewAlive+` FOR UPDATE OF p)
 SELECT slot,deadline FROM held WHERE deadline>clock_timestamp()`, c.CaptureID, c.ClaimID).Scan(&slot, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return assets.ErrConflict
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE recording_live_previews SET completed_sequence=CASE WHEN $3 THEN $4 ELSE completed_sequence END,vtt=CASE WHEN $3 THEN $5 ELSE vtt END,claim_id=NULL,claimed_until=NULL,next_attempt_at=now()+CASE WHEN $3 THEN interval '0 seconds' ELSE interval '5 minutes' END WHERE capture_id=$1 AND claim_id=$2`, c.CaptureID, c.ClaimID, ready, c.Last, vtt); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE recording_processing_slots SET job_id=NULL,claim_id=NULL,leased_until=NULL WHERE slot=$1`, slot); err != nil {
		return err
	}
	if s.livePreviewOwner != nil {
		ownerUntil, err := s.livePreviewOwner.lock(ctx, tx)
		if err != nil {
			return err
		}
		if ownerUntil.Before(until) {
			until = ownerUntil
		}
	}
	if err := checkLiveDeadline(ctx, tx, until); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RecordingPackageStore) LivePreviewProgress(ctx context.Context, id string) (int, string, error) {
	var last int
	var vtt string
	err := s.db.QueryRowContext(ctx, `SELECT completed_sequence,vtt FROM recording_live_previews WHERE capture_id=$1`, id).Scan(&last, &vtt)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, "WEBVTT\n\n", nil
	}
	return last, vtt, err
}
