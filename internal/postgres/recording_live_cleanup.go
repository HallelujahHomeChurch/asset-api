package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hhc/asset-api/internal/assets"
)

// The six-hour writer grace covers the existing worker's 5.5-hour deadline.
// Failed remote captures retain seven days; normal VOD final objects are owned
// by the package retention policy and never enumerated by this cleanup.
const captureCleanupSafeAt = `GREATEST(c.expires_at+interval '6 hours',
 CASE WHEN ` + capturePackageTerminal + ` THEN COALESCE(c.terminal_at,%[1]s)+interval '7 days'
 WHEN c.state IN ('failed','expired','aborted') OR c.package_id IS NULL THEN COALESCE(c.terminal_at,c.expires_at)+interval '7 days' ELSE c.expires_at END,
 l.read_grant_until,l.claimed_until)<=%[1]s
 AND NOT EXISTS(SELECT 1 FROM recording_processing_slots s WHERE s.job_id IN (c.id,'live:'||c.id,'preview:'||c.id,'repair:'||c.id) AND s.leased_until>%[1]s)`

const liveAttemptSweepLimit = 100

var captureCleanupSafe = fmt.Sprintf(captureCleanupSafeAt, "clock_timestamp()")

// Shared sprites serve all capture-backed VOD. B1 playback also reads the
// canonical capture media; temporary validation attempts are never VOD inputs.
const captureVODRetained = `EXISTS(SELECT 1 FROM recording_packages p WHERE p.id=c.package_id AND p.state IN ('ready','expired') AND p.ready_at IS NOT NULL AND GREATEST(p.media_expires_at+interval '1 hour',p.grant_cleanup_after)>clock_timestamp())`

// The package is authoritative even when no client has polled capture status.
const capturePackageTerminal = `EXISTS(SELECT 1 FROM recording_packages cp WHERE cp.id=c.package_id AND cp.state IN ('failed','expired'))`

// Bulk receipts apply only to expired packages owned by this terminal capture.
const expiredLiveAttemptOwner = `c.state='expired' AND c.terminal_at IS NOT NULL
 AND EXISTS(SELECT 1 FROM recording_packages p WHERE p.id=c.package_id AND p.id=c.id AND p.recording_id=c.recording_id
 AND p.state='expired' AND p.media_expires_at IS NOT NULL
 AND GREATEST(p.media_expires_at+interval '1 hour',p.grant_cleanup_after,p.claimed_until,p.preview_claimed_until)<=clock_timestamp())
 AND NOT EXISTS(SELECT 1 FROM recording_retention_overrides o WHERE o.recording_id=c.recording_id AND o.permanent)`

// Reuse the owner/capture/live/slot/package lock order and terminal fencing in
// UpdateCapture. The first observed failure starts a conservative seven-day
// recovery hold; a persisted terminal timestamp is never extended on replay.
// Bound reconciliation independently of candidate selection: any backlog stays
// protected by authoritative predicates and cannot block runnable live work.
func (s *RecordingCaptureStore) reconcileTerminalPackages(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT c.id FROM recording_captures c WHERE c.state IN ('uploading','freezing','validating','ready') AND `+capturePackageTerminal+` ORDER BY c.created_at LIMIT 100`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = s.GetCapture(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *RecordingCaptureStore) ReconcileLive(ctx context.Context, empty func(context.Context, string) (bool, error), deleteObjects func(context.Context, []string) error) error {
	if err := s.reconcileTerminalPackages(ctx); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id WHERE l.cleanup_after<=clock_timestamp() AND `+captureCleanupSafe+` ORDER BY l.cleanup_after LIMIT 10`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var failures error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		if err := s.cleanupLive(ctx, id, empty, deleteObjects); err != nil {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}
func (s *RecordingCaptureStore) cleanupLive(ctx context.Context, id string, empty func(context.Context, string) (bool, error), deleteObjects func(context.Context, []string) error) error {
	// No new writer or grant can pass capture expiry. Rechecking the deadline and
	// lease fences immediately before remote work avoids reviving an active scope.
	// Capture the existing lease/grace decision before fencing an expired
	// package. The fencing transition starts a new terminal-capture grace for
	// future sweeps; it must not invalidate the sweep already eligible here.
	tx, err := beginRecordingPolicyTx(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var revision int64
	var safe, retainPreviews, hasBroadcastPolicy, terminal, expiredOwner bool
	err = tx.QueryRowContext(ctx, `SELECT l.revision,`+captureCleanupSafe+`,`+captureVODRetained+`,EXISTS(SELECT 1 FROM recording_broadcast_ranges b WHERE b.capture_id=c.id),c.terminal_at IS NOT NULL AND c.state IN ('failed','expired','aborted'),`+expiredLiveAttemptOwner+` FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id WHERE c.id=$1 FOR UPDATE OF c`, id).Scan(&revision, &safe, &retainPreviews, &hasBroadcastPolicy, &terminal, &expiredOwner)
	if err != nil || !safe {
		return err
	}
	if !retainPreviews {
		if _, err = tx.ExecContext(ctx, `UPDATE recording_packages SET state='expired',cleanup_after=clock_timestamp() WHERE id=$1 AND state='ready' AND GREATEST(media_expires_at+interval '1 hour',grant_cleanup_after)<=clock_timestamp()`, id); err != nil {
			return err
		}
	}
	// A missing policy allows legacy grants without an epoch. Retire only
	// after capture/live/writer recovery and all possible final-package grants
	// have expired. The capture row also serializes policy writes through R2.
	var retireBroadcast bool
	if hasBroadcastPolicy && terminal && !retainPreviews {
		err := tx.QueryRowContext(ctx, `UPDATE recording_live SET broadcast_retired=true WHERE capture_id=$1 AND NOT EXISTS(
   SELECT 1 FROM recording_packages p WHERE p.id=$1 AND (p.state NOT IN ('expired','failed') OR GREATEST(p.media_expires_at+interval '1 hour',p.grant_cleanup_after)>clock_timestamp()))
   RETURNING broadcast_retired`, id).Scan(&retireBroadcast)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE recording_live SET cleanup_after=clock_timestamp()+interval '5 minutes' WHERE capture_id=$1`, id); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM recording_capture_objects WHERE capture_id=$1 ORDER BY path`, id)
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		paths = append(paths, path)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	remove := func(keys []string) error {
		for len(keys) > 0 {
			n := min(1000, len(keys))
			if err := deleteObjects(ctx, keys[:n]); err != nil {
				return err
			}
			keys = keys[n:]
		}
		return nil
	}
	retainMedia := retainPreviews && hasBroadcastPolicy
	staging, live := []string{}, []string{}
	prefix := "recordings/captures/" + id + "/final/"
	for _, path := range paths {
		staging = append(staging, (assets.RecordingPackage{ID: id}).StagingKey(path))
		if !retainMedia && path != "master.m3u8" && path != "1080p/index.m3u8" && path != "720p/index.m3u8" && path != "480p/index.m3u8" {
			live = append(live, prefix+path)
		}
	}
	var previewCount int
	if err = s.db.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(SELECT 1 FROM recording_live_previews WHERE capture_id=$1) OR EXISTS(SELECT 1 FROM recording_preview_attempts WHERE package_id=$1) THEN GREATEST(published_sequence+1,(SELECT count(*) FROM recording_capture_objects WHERE capture_id=$1 AND path LIKE '480p/seg-%.m4s')) ELSE 0 END FROM recording_live WHERE capture_id=$1`, id).Scan(&previewCount); err != nil {
		return err
	}
	if !retainPreviews && previewCount > 0 {
		live = append(live, prefix+"previews/current.json")
		// Include interrupted live writes and final VOD sprites beyond the live waterline.
		for seq := 0; seq < previewCount; seq++ {
			live = append(live, fmt.Sprintf("%spreviews/shared/seg-%06d.jpg", prefix, seq), fmt.Sprintf("%spreviews/shared/seg-%06d.vtt", prefix, seq), fmt.Sprintf("%spreviews/%d/index.vtt", prefix, seq+1))
		}
	}
	if !retainMedia {
		live = append(live, prefix+"current.json")
		for rev := int64(1); rev <= revision; rev++ {
			for _, name := range []string{"master.m3u8", "1080p/index.m3u8", "720p/index.m3u8", "480p/index.m3u8"} {
				live = append(live, fmt.Sprintf("%splaylists/%d/%s", prefix, rev, name))
			}
		}
	}
	if retireBroadcast {
		live = append(live, prefix+"broadcast.json")
	}
	if err = remove(staging); err != nil {
		return err
	}
	if err = remove(live); err != nil {
		return err
	}
	retireAll := !retainPreviews && (!hasBroadcastPolicy || retireBroadcast)
	// Sweep previously untouched attempts first, then revisit least recently
	// swept attempts so a late provider write can be removed on any page.
	attempts, err := s.db.QueryContext(ctx, `SELECT claim_id,sequence,purged AND final_media_cleaned FROM recording_live_attempts WHERE capture_id=$1 ORDER BY CASE WHEN $2 THEN purged ELSE final_media_cleaned END,purged,last_swept_at NULLS FIRST,created_at,claim_id LIMIT $3`, id, retainMedia, liveAttemptSweepLimit)
	if err != nil {
		return err
	}
	type attempt struct {
		id      string
		seq     int
		cleaned bool
	}
	var work []attempt
	for attempts.Next() {
		var a attempt
		if err = attempts.Scan(&a.id, &a.seq, &a.cleaned); err != nil {
			attempts.Close()
			return err
		}
		work = append(work, a)
	}
	err = attempts.Err()
	attempts.Close()
	if err != nil {
		return err
	}
	// Pending attempts sort first on a terminal sweep. A full pending page
	// justifies fresh owner listings. Small tails and daily late-write sweeps
	// reuse the existing bounded page without extra provider reads.
	if empty != nil && expiredOwner && retireAll && len(work) == liveAttemptSweepLimit && !work[len(work)-1].cleaned {
		// List fresh after canonical cleanup. A nonempty namespace takes the
		// ordinary path, which deletes only objects belonging to known attempts.
		ok, err := empty(ctx, id)
		if err != nil {
			return err
		}
		if ok {
			return s.confirmEmptyLiveAttempts(ctx, id)
		}
	}
	substitutes := make(map[int]bool)
	for _, a := range work {
		if !retainMedia && a.seq > 0 && !substitutes[a.seq] {
			var keys []string
			for _, r := range assets.LiveRenditions() {
				keys = append(keys, fmt.Sprintf("%s%s/sub-seg-%06d.m4s", prefix, r.Name, a.seq))
			}
			if err = remove(keys); err != nil {
				return err
			}
			substitutes[a.seq] = true
		}
		keys := []string{}
		for _, r := range assets.LiveRenditions() {
			base := "recordings/packages/" + id + "/final/" + a.id + "/" + r.Name + "/"
			keys = append(keys, base+"init.mp4", fmt.Sprintf("%sseg-%06d.m4s", base, a.seq))
		}
		if err = remove(keys); err != nil {
			return err
		}
		if _, err = s.db.ExecContext(ctx, `UPDATE recording_live_attempts SET purged=true,final_media_cleaned=final_media_cleaned OR $2,last_swept_at=clock_timestamp() WHERE claim_id=$1`, a.id, !retainMedia); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, finishLiveCleanup, id, retireAll)
	return err
}

const finishLiveCleanup = `UPDATE recording_live SET media_cleaned_at=CASE WHEN $2 AND NOT EXISTS(SELECT 1 FROM recording_live_attempts WHERE capture_id=$1 AND NOT final_media_cleaned) THEN COALESCE(media_cleaned_at,clock_timestamp()) ELSE media_cleaned_at END,cleanup_after=CASE WHEN EXISTS(SELECT 1 FROM recording_live_attempts WHERE capture_id=$1 AND (NOT purged OR $2 AND NOT final_media_cleaned)) THEN clock_timestamp()+interval '1 minute' ELSE clock_timestamp()+interval '24 hours' END WHERE capture_id=$1`

func (s *RecordingCaptureStore) confirmEmptyLiveAttempts(ctx context.Context, id string) error {
	tx, err := beginRecordingPolicyTx(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Recheck ownership, terminal retention and all writer/grant fences after
	// the provider read. Serialize the batch and aggregate receipt together.
	var eligible bool
	err = tx.QueryRowContext(ctx, `SELECT true FROM recording_captures c
 JOIN recording_live l ON l.capture_id=c.id
 WHERE c.id=$1 AND `+expiredLiveAttemptOwner+`
 AND (l.broadcast_retired OR NOT EXISTS(SELECT 1 FROM recording_broadcast_ranges b WHERE b.capture_id=c.id))
 AND `+captureCleanupSafe+` FOR UPDATE OF c,l`, id).Scan(&eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `WITH batch AS (
 SELECT claim_id FROM recording_live_attempts WHERE capture_id=$1 AND (NOT purged OR NOT final_media_cleaned)
 ORDER BY claim_id LIMIT 1000
 ) UPDATE recording_live_attempts a SET purged=true,final_media_cleaned=true,last_swept_at=clock_timestamp()
 FROM batch WHERE a.claim_id=batch.claim_id AND a.capture_id=$1`, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, finishLiveCleanup, id, true); err != nil {
		return err
	}
	return tx.Commit()
}
