package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Read back only terminal media whose workers already accepted every provider
// deletion. Covers use a recording-wide prefix, so shared epochs can be
// verified only after their owner has no live or materializing media.
const verifyRecordingEligible = `p.state='expired' AND p.storage_verified_at IS NULL AND ` + packageCleanupReceipts + `
 AND NOT EXISTS(SELECT 1 FROM recording_retention_overrides o WHERE o.recording_id=p.recording_id AND o.permanent)
 AND NOT EXISTS(SELECT 1 FROM recording_packages other WHERE other.recording_id=p.recording_id AND other.state NOT IN ('expired','failed'))
 AND NOT EXISTS(SELECT 1 FROM recording_captures c WHERE c.recording_id=p.recording_id AND c.terminal_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM recording_sources s WHERE s.recording_id=p.recording_id AND (s.state IN ('uploading','finalizing','queued','processing') OR (s.state='failed' AND s.processing_error='retry' AND s.retry_until>now() AND s.processing_attempts<3)))`

func (s *RecordingPackageStore) VerifyCleanedStorage(ctx context.Context, empty func(context.Context, string, string, bool) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `WITH batch AS (SELECT p.id FROM recording_packages p WHERE p.storage_verify_after<=now() AND `+verifyRecordingEligible+` ORDER BY p.storage_verify_after,p.id LIMIT 20 FOR UPDATE OF p SKIP LOCKED)
 UPDATE recording_packages p SET storage_verify_after=clock_timestamp()+interval '1 hour' FROM batch WHERE batch.id=p.id RETURNING p.id,p.recording_id,p.storage_verify_after,EXISTS(SELECT 1 FROM recording_captures c WHERE c.id=p.id)`)
	if err != nil {
		return err
	}
	type item struct {
		id, recording string
		lease         time.Time
		capture       bool
	}
	var batch []item
	for rows.Next() {
		var i item
		if err := rows.Scan(&i.id, &i.recording, &i.lease, &i.capture); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, i)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failures error
	var remaining int
	for _, i := range batch {
		ok, err := empty(ctx, i.id, i.recording, i.capture)
		if err == nil && ok {
			_, err = s.db.ExecContext(ctx, `UPDATE recording_packages p SET storage_verified_at=clock_timestamp() WHERE p.id=$1 AND p.storage_verify_after=$2 AND `+verifyRecordingEligible, i.id, i.lease)
		}
		if err == nil && !ok {
			remaining++
		}
		failures = errors.Join(failures, err)
	}
	if remaining > 0 {
		slog.WarnContext(ctx, "recording_storage_verification_nonempty", "count", remaining)
	}
	return failures
}
