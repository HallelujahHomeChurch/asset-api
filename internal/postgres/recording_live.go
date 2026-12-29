package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/recordingqueue"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type RecordingLiveSnapshot struct {
	Segments          []assets.RecordingLiveSegment
	Revision          int64
	PublishedRevision int64
	PublishedSequence int
	Ended             bool
	endPublished      bool
}
type RecordingLiveClaim struct {
	EndOnly  bool
	Capture  assets.RecordingCapture
	ClaimID  string
	Sequence int
	Objects  []assets.RecordingPackageObject
	Snapshot RecordingLiveSnapshot
}

func readLiveSnapshot(ctx context.Context, tx *sql.Tx, id string) (RecordingLiveSnapshot, error) {
	var value RecordingLiveSnapshot
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT segments,revision,published_revision,published_sequence,ended,ended_at IS NOT NULL FROM recording_live WHERE capture_id=$1 FOR UPDATE`, id).Scan(&raw, &value.Revision, &value.PublishedRevision, &value.PublishedSequence, &value.Ended, &value.endPublished)
	if errors.Is(err, sql.ErrNoRows) {
		return value, assets.ErrNotFound
	}
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(raw, &value.Segments)
	return value, err
}

// Capture transactions always take owner -> capture -> live -> slot. Package
// workers use slot -> package and never lock a capture row in the opposite order.
func (s *RecordingCaptureStore) liveTransaction(ctx context.Context, id, claim string, fn func(*sql.Tx, assets.RecordingCapture, RecordingLiveSnapshot) error) error {
	return s.liveTransactionWithRepair(ctx, id, claim, nil, fn)
}

func (s *RecordingCaptureStore) liveTransactionWithRepair(ctx context.Context, id, claim string, repair *LiveRepair, fn func(*sql.Tx, assets.RecordingCapture, RecordingLiveSnapshot) error) (result error) {
	tx, err := beginRecordingPolicyTx(ctx, s.db)
	if err != nil {
		return err
	}
	// Only an uncommitted admission is safe to defer. Recheck the wake
	// after rollback so a lock timeout cannot hide a lost generation.
	admission := s.liveOwner != nil && claim == "" && repair == nil
	defer func() {
		_ = tx.Rollback()
		var pg *pgconn.PgError
		if admission && ctx.Err() == nil && errors.As(result, &pg) && pg.Code == "55P03" {
			if err := s.checkLiveOwner(ctx); err != nil {
				result = err
			} else {
				result = errLiveContested
			}
		}
	}()
	if err = s.boundLiveTxFor(ctx, tx, admission); err != nil {
		return err
	}
	var recording string
	if err = tx.QueryRowContext(ctx, `SELECT recording_id FROM recording_captures WHERE id=$1`, id).Scan(&recording); errors.Is(err, sql.ErrNoRows) {
		return assets.ErrNotFound
	} else if err != nil {
		return err
	}
	if err = checkRecordingNotDeleted(ctx, tx, recording); err != nil {
		return err
	}
	c, err := scanCapture(tx.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM recording_captures WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return err
	}
	if c.TerminalAt != nil || !time.Now().Before(c.ExpiresAt) || (c.State != "uploading" && c.State != "freezing" && c.State != "validating" && c.State != "ready") {
		return assets.ErrConflict
	}
	if c.PackageID != nil {
		var state string
		if err = tx.QueryRowContext(ctx, `SELECT state FROM recording_packages WHERE id=$1`, *c.PackageID).Scan(&state); err != nil {
			return err
		}
		if state == "failed" || state == "expired" {
			return assets.ErrConflict
		}
	}
	snapshot, err := readLiveSnapshot(ctx, tx, id)
	if err != nil {
		return err
	}
	// Remember the original deadline even if fn extends or releases the
	// claim. A slot lock wait must never revive an expired media lease.
	var originalDeadline time.Time
	if repair != nil {
		originalDeadline, err = lockRepairDeadline(ctx, tx, *repair)
		if err != nil {
			return err
		}
	} else if claim != "" {
		err = tx.QueryRowContext(ctx, `WITH held AS MATERIALIZED (
 SELECT LEAST(s.leased_until,l.claimed_until) AS deadline
 FROM recording_processing_slots s JOIN recording_live l ON l.claim_id=s.claim_id
 WHERE s.job_id=$1 AND s.claim_id=$2 AND l.capture_id=$3
 AND s.leased_until IS NOT NULL AND l.claimed_until IS NOT NULL
 FOR UPDATE OF s)
 SELECT deadline FROM held WHERE deadline>clock_timestamp()`, "live:"+id, claim, id).Scan(&originalDeadline)
		if errors.Is(err, sql.ErrNoRows) {
			return assets.ErrConflict
		}
		if err != nil {
			return err
		}
	}
	if err = fn(tx, c, snapshot); err != nil {
		return err
	}
	if err = s.fenceLiveTx(ctx, tx, id, originalDeadline); err != nil {
		return err
	}
	admission = false
	return tx.Commit()
}

var errLiveContested = errors.New("live admission lock contested")

func (s *RecordingCaptureStore) ClaimLiveValidation(ctx context.Context) (RecordingLiveClaim, error) {
	var claim RecordingLiveClaim
	// Event admission already excludes terminal packages in both the
	// candidate query and the claim transaction. Leave their reconciliation
	// to maintenance, where an unrelated owner lock cannot block live intake.
	if s.liveOwner == nil {
		if err := s.reconcileTerminalPackages(ctx); err != nil {
			return claim, err
		}
	}
	// Try a different recording within the same admission budget. The
	// transaction still locks owner -> capture -> live -> slot and rechecks
	// both media availability and event authority before granting a claim.
	query := liveWakeCandidate
	var args []any
	for range 2 {
		var id string
		err := s.db.QueryRowContext(ctx, query, args...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return claim, assets.ErrNotFound
		}
		if err != nil {
			return claim, err
		}
		attempt, err := s.claimLiveCandidate(ctx, id)
		if !errors.Is(err, errLiveContested) {
			return attempt, err
		}
		query, args = liveAlternateCandidate, []any{id}
	}
	return claim, assets.ErrNotFound
}

func (s *RecordingCaptureStore) claimLiveCandidate(ctx context.Context, id string) (RecordingLiveClaim, error) {
	var claim RecordingLiveClaim
	err := s.liveTransaction(ctx, id, "", func(tx *sql.Tx, c assets.RecordingCapture, snapshot RecordingLiveSnapshot) error {
		var available bool
		if err := tx.QueryRowContext(ctx, `SELECT (claimed_until IS NULL OR claimed_until<=clock_timestamp()) AND next_attempt_at<=clock_timestamp() FROM recording_live WHERE capture_id=$1`, id).Scan(&available); err != nil {
			return err
		}
		if !available {
			return assets.ErrNotFound
		}
		var slot int
		if err := tx.QueryRowContext(ctx, claimLiveSlot).Scan(&slot); errors.Is(err, sql.ErrNoRows) {
			return assets.ErrNotFound
		} else if err != nil {
			return err
		}
		claim = RecordingLiveClaim{Capture: c, ClaimID: newStoreID(), Sequence: len(snapshot.Segments), Snapshot: snapshot}
		if c.PackageID != nil && c.Inventory != nil && len(c.Inventory.Renditions) == 3 && len(snapshot.Segments) > 0 && !snapshot.Ended {
			claim.EndOnly = true
			for _, r := range c.Inventory.Renditions {
				if r.SegmentCount != len(snapshot.Segments) {
					claim.EndOnly = false
				}
			}
		}
		if snapshot.Revision == snapshot.PublishedRevision && !claim.EndOnly {
			if snapshot.Ended || claim.Sequence >= assets.RecordingMaxSegments {
				return assets.ErrNotFound
			}
			for _, r := range assets.LiveRenditions() {
				for _, path := range []string{r.Name + "/init.mp4", fmt.Sprintf("%s/seg-%06d.m4s", r.Name, claim.Sequence)} {
					var o assets.RecordingPackageObject
					o.Path = path
					if err := tx.QueryRowContext(ctx, `SELECT size_bytes,sha256 FROM recording_capture_objects WHERE capture_id=$1 AND path=$2 AND state IN ('queued','verified')`, id, path).Scan(&o.SizeBytes, &o.SHA256); errors.Is(err, sql.ErrNoRows) {
						if claim.Sequence > 0 {
							continue
						}
						return assets.ErrNotFound
					} else if err != nil {
						return err
					}
					claim.Objects = append(claim.Objects, o)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET claim_id=$2,claimed_until=clock_timestamp()+interval '2 minutes' WHERE capture_id=$1`, id, claim.ClaimID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recording_processing_slots SET job_id=$2,claim_id=$3,leased_until=clock_timestamp()+interval '2 minutes' WHERE slot=$1`, slot, "live:"+id, claim.ClaimID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO recording_live_attempts(claim_id,capture_id,sequence) VALUES($1,$2,$3)`, claim.ClaimID, id, min(claim.Sequence, assets.RecordingMaxSegments-1))
		return err
	})
	return claim, err
}
func (s *RecordingCaptureStore) HeartbeatLive(ctx context.Context, claim RecordingLiveClaim) error {
	return s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, _ assets.RecordingCapture, _ RecordingLiveSnapshot) error {
		if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET claimed_until=clock_timestamp()+interval '2 minutes' WHERE capture_id=$1`, claim.Capture.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE recording_processing_slots SET leased_until=clock_timestamp()+interval '2 minutes' WHERE claim_id=$1`, claim.ClaimID)
		return err
	})
}
func (s *RecordingCaptureStore) CommitLiveBatch(ctx context.Context, claim RecordingLiveClaim, batch map[string]assets.RecordingLiveFragment) (RecordingLiveSnapshot, error) {
	var result RecordingLiveSnapshot
	err := s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, c assets.RecordingCapture, snapshot RecordingLiveSnapshot) error {
		if snapshot.Revision != snapshot.PublishedRevision || snapshot.Ended || len(snapshot.Segments) != claim.Sequence {
			return assets.ErrConflict
		}
		normalTail := c.PackageID != nil && c.Inventory != nil && len(c.Inventory.Renditions) == 3
		if normalTail {
			for _, r := range c.Inventory.Renditions {
				if r.SegmentCount != claim.Sequence+1 {
					normalTail = false
				}
			}
		}
		segments, err := assets.AppendAvailableLiveSegment(snapshot.Segments, batch, normalTail, claim.Capture.SegmentFrames)
		if err != nil {
			if c.Inventory != nil && errors.Is(err, assets.ErrCaptureMissingObjects) {
				return assets.ErrInvalidUpload
			}
			return err
		}
		revision := snapshot.Revision + 1
		if normalTail {
			revision++
		}
		for name, fragment := range segments[claim.Sequence].Renditions {
			if fragment.Gap {
				if _, err := tx.ExecContext(ctx, `INSERT INTO recording_live_repairs(capture_id,sequence,rendition,next_attempt_at) VALUES($1,$2,$3,now()+interval '20 seconds')`, c.ID, claim.Sequence, name); err != nil {
					return err
				}
			}
		}
		raw, err := json.Marshal(segments)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_live SET segments=$2,revision=$3,ended=$4 WHERE capture_id=$1`, c.ID, raw, revision, normalTail); err != nil {
			return err
		}
		for _, o := range claim.Objects {
			rendition, _, _ := strings.Cut(o.Path, "/")
			if f, ok := batch[rendition]; !ok || f.Gap {
				continue
			}
			result, err := tx.ExecContext(ctx, `UPDATE recording_capture_objects SET state='verified' WHERE capture_id=$1 AND path=$2 AND sha256=$3 AND size_bytes=$4 AND state IN ('queued','verified')`, c.ID, o.Path, o.SHA256, o.SizeBytes)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return assets.ErrConflict
			}
		}
		result = RecordingLiveSnapshot{Segments: segments, Revision: revision, PublishedRevision: snapshot.PublishedRevision, PublishedSequence: snapshot.PublishedSequence, Ended: normalTail}
		return nil
	})
	return result, err
}
func (s *RecordingCaptureStore) FinishLivePublication(ctx context.Context, claim RecordingLiveClaim, revision int64) error {
	advanced := false
	err := s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, c assets.RecordingCapture, snapshot RecordingLiveSnapshot) error {
		if snapshot.Revision != revision || len(snapshot.Segments) == 0 {
			return assets.ErrConflict
		}
		last := len(snapshot.Segments) - 1
		if last < snapshot.PublishedSequence {
			return assets.ErrConflict
		}
		advanced = last > snapshot.PublishedSequence
		mediaEnd := min(float64(assets.RecordingMaxDurationSeconds), snapshot.Segments[last].Renditions["1080p"].End-snapshot.Segments[0].Renditions["1080p"].Start)
		if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET published_revision=revision,published_sequence=$2,published_media_end=$3,last_advanced_at=clock_timestamp(),ended_at=CASE WHEN ended THEN COALESCE(ended_at,clock_timestamp()) ELSE NULL END,claim_id=NULL,claimed_until=NULL,next_attempt_at=clock_timestamp(),
 attempts=0,retry_failures=CASE WHEN $4 THEN 0 ELSE retry_failures END,
 waiting_for_seal_sequence=CASE WHEN $4 THEN NULL ELSE waiting_for_seal_sequence END,
 retry_started_at=CASE WHEN $4 THEN NULL ELSE retry_started_at END,
 retry_handoff_at=CASE WHEN $4 THEN NULL ELSE retry_handoff_at END
 WHERE capture_id=$1`, c.ID, last, mediaEnd, advanced || (snapshot.Ended && !snapshot.endPublished)); err != nil {
			return err
		}
		return releaseLiveClaim(ctx, tx, claim)
	})

	if err == nil && advanced {
		s.publications.Add(1)
	}
	return err
}
func (s *RecordingCaptureStore) Publications() int64 { return s.publications.Load() }
func releaseLiveClaim(ctx context.Context, tx *sql.Tx, claim RecordingLiveClaim) error {
	if _, err := tx.ExecContext(ctx, `UPDATE recording_live_attempts SET finished_at=clock_timestamp() WHERE claim_id=$1`, claim.ClaimID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE recording_processing_slots SET job_id=NULL,claim_id=NULL,leased_until=NULL WHERE claim_id=$1`, claim.ClaimID)
	return err
}

// A decoded short tail is immutable. Only the producer seal can validate
// its position, even when another segment has already arrived.
func (s *RecordingCaptureStore) DeferLiveInput(ctx context.Context, claim RecordingLiveClaim, shortTail bool) error {
	return s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, c assets.RecordingCapture, _ RecordingLiveSnapshot) error {
		var seq *int
		if shortTail && c.Inventory == nil {
			seq = &claim.Sequence
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET claim_id=NULL,claimed_until=NULL,
    waiting_for_seal_sequence=$2,attempts=0,retry_failures=0,retry_started_at=NULL,
    next_attempt_at=clock_timestamp()+CASE WHEN $3 THEN interval '0' ELSE interval '5 seconds' END
    WHERE capture_id=$1`, c.ID, seq, shortTail && c.Inventory != nil); err != nil {
			return err
		}
		return releaseLiveClaim(ctx, tx, claim)
	})
}

func (s *RecordingCaptureStore) FailLiveClaim(ctx context.Context, claim RecordingLiveClaim, permanent bool) error {
	var handoff bool
	err := s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, c assets.RecordingCapture, snapshot RecordingLiveSnapshot) error {
		// Publication of an already committed segment resumes with Sequence
		// incremented. PublishedSequence stays fixed until the pointer succeeds.
		// Replaying a repair can block the next segment or ENDLIST. Count
		// only those blocked retries. A single repair failure must not
		// trigger a handoff just because a previous segment retry was old.
		repair := snapshot.Revision > snapshot.PublishedRevision && len(snapshot.Segments) == snapshot.PublishedSequence+1 && !snapshot.Ended
		track := s.liveOwner != nil && !permanent && !snapshot.endPublished
		if track && repair {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE((`+liveInputReady+`) OR `+liveEndReady+`,false)
            FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id WHERE c.id=$1`, c.ID).Scan(&track); err != nil {
				return err
			}
		}
		err := tx.QueryRowContext(ctx, `UPDATE recording_live SET claim_id=NULL,claimed_until=NULL,
    attempts=attempts+1,retry_failures=retry_failures+CASE WHEN $2 THEN 1 ELSE 0 END,
    next_attempt_at=clock_timestamp()+make_interval(secs=>LEAST(60,5*(attempts+1))),
    retry_started_at=CASE WHEN $2 THEN COALESCE(retry_started_at,clock_timestamp()) ELSE retry_started_at END
    WHERE capture_id=$1
    RETURNING $2 AND (retry_failures>=4 OR (NOT $3 AND retry_started_at<=clock_timestamp()-interval '30 seconds'))
     AND (retry_handoff_at IS NULL OR retry_handoff_at<=clock_timestamp()-interval '5 minutes')`,
			c.ID, track, repair).Scan(&handoff)
		if err != nil {
			return err
		}
		if handoff {
			if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET retry_handoff_at=clock_timestamp(),retry_started_at=NULL,retry_failures=0 WHERE capture_id=$1`, c.ID); err != nil {
				return err
			}
		}
		if permanent {
			if _, err := tx.ExecContext(ctx, `UPDATE recording_captures SET state='failed',terminal_at=clock_timestamp(),terminal_reason='live_invalid' WHERE id=$1`, c.ID); err != nil {
				return err
			}
		}
		return releaseLiveClaim(ctx, tx, claim)
	})
	// Signal only after the lease fence and transaction commit have succeeded.
	if err == nil && handoff {
		return recordingqueue.ErrLiveRetryHandoff
	}
	return err
}
func (s *RecordingCaptureStore) LiveProgress(ctx context.Context, id string) (assets.RecordingLiveProgress, error) {
	value := assets.RecordingLiveProgress{LastSequence: -1}
	err := s.db.QueryRowContext(ctx, `SELECT published_revision,published_sequence,published_media_end,last_advanced_at,ended_at,ended AND published_revision=revision FROM recording_live WHERE capture_id=$1`, id).Scan(&value.Revision, &value.LastSequence, &value.MediaEndSeconds, &value.LastAdvancedAt, &value.EndedAt, &value.Ended)
	if errors.Is(err, sql.ErrNoRows) {
		return value, assets.ErrNotFound
	}
	return value, err
}

func (s *RecordingCaptureStore) CommitLiveEnd(ctx context.Context, claim RecordingLiveClaim) (RecordingLiveSnapshot, error) {
	var result RecordingLiveSnapshot
	err := s.liveTransaction(ctx, claim.Capture.ID, claim.ClaimID, func(tx *sql.Tx, c assets.RecordingCapture, snapshot RecordingLiveSnapshot) error {
		if snapshot.PublishedRevision != snapshot.Revision || snapshot.Ended || len(snapshot.Segments) == 0 || c.PackageID == nil || c.Inventory == nil || len(c.Inventory.Renditions) != 3 {
			return assets.ErrConflict
		}
		for _, r := range c.Inventory.Renditions {
			if r.SegmentCount != len(snapshot.Segments) {
				return assets.ErrConflict
			}
		}
		snapshot.Ended = true
		snapshot.Revision++
		if _, err := tx.ExecContext(ctx, `UPDATE recording_live SET revision=$2,ended=true WHERE capture_id=$1`, c.ID, snapshot.Revision); err != nil {
			return err
		}
		result = snapshot
		return nil
	})
	return result, err
}

// Keep a bounded standby window while another worker owns the active input;
// claim fencing still prevents concurrent validation of the same capture.
func (s *RecordingCaptureStore) LiveInputPending(ctx context.Context) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id WHERE c.state IN ('uploading','freezing','validating','ready') AND c.terminal_at IS NULL AND NOT (`+capturePackageTerminal+`) AND c.expires_at>clock_timestamp() AND GREATEST(c.created_at,c.last_media_confirmed_at,l.last_advanced_at)>clock_timestamp()-interval '2 minutes' AND NOT l.ended)`).Scan(&pending)
	return pending, err
}
