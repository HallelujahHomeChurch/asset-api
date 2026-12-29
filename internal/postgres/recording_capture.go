package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/diagnostics"
	"sync/atomic"
	"time"
)

type RecordingCaptureStore struct {
	publications     atomic.Int64
	liveOwner        *liveOwner
	db               *sql.DB
	broadcastObjects assets.RecordingBroadcastObjects
}

func NewRecordingCaptureStore(db *sql.DB) *RecordingCaptureStore {
	return &RecordingCaptureStore{db: db}
}

const captureIdentityColumns = `id,actor_id,recording_id,create_key,state,created_at,expires_at,declared_bytes,declared_objects,`
const captureStateColumns = `package_id,inventory,terminal_at,terminal_reason,broadcast_epoch,segment_frames,last_media_confirmed_at,idle_end_sequence_exclusive,recovery_version,recovery_active,recovery_activation_at,recovery_baseline_end,recovery_segment_ns,recovery_common_end,recovery_common_accepted_at,recovery_deadline`
const captureColumns = captureIdentityColumns + `receipts,` + captureStateColumns
const captureObservationColumns = captureIdentityColumns + `'{}'::jsonb,` + captureStateColumns

func scanCapture(row *sql.Row) (assets.RecordingCapture, error) {
	var c assets.RecordingCapture
	var receipts, inv []byte
	err := row.Scan(&c.ID, &c.ActorID, &c.RecordingID, &c.CreateKey, &c.State, &c.CreatedAt, &c.ExpiresAt, &c.DeclaredBytes, &c.DeclaredObjects, &receipts, &c.PackageID, &inv, &c.TerminalAt, &c.TerminalReason, &c.BroadcastEpoch, &c.SegmentFrames, &c.LastMediaConfirmedAt, &c.IdleEndSequenceExclusive, &c.Recovery.Version, &c.Recovery.Active, &c.Recovery.ActivationAt, &c.Recovery.BaselineEnd, &c.Recovery.SegmentDuration, &c.Recovery.CommonEnd, &c.Recovery.LastCommonConfirmedAt, &c.Recovery.Deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return c, assets.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(receipts, &c.Receipts); err != nil {
		return c, err
	}
	if len(inv) > 0 {
		err = json.Unmarshal(inv, &c.Inventory)
	}
	return c, err
}
func readCaptureObjects(ctx context.Context, tx *sql.Tx, c *assets.RecordingCapture) error {
	rows, err := tx.QueryContext(ctx, `SELECT path,size_bytes,sha256,state FROM recording_capture_objects WHERE capture_id=$1 ORDER BY path`, c.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	c.Objects = []assets.RecordingCaptureObject{}
	for rows.Next() {
		var o assets.RecordingCaptureObject
		if err = rows.Scan(&o.Path, &o.SizeBytes, &o.SHA256, &o.State); err != nil {
			return err
		}
		c.Objects = append(c.Objects, o)
	}
	return rows.Err()
}
func (s *RecordingCaptureStore) CreateCapture(ctx context.Context, c assets.RecordingCapture) (assets.RecordingCapture, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	if err = checkRecordingNotDeleted(ctx, tx, c.RecordingID); err != nil {
		return c, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('recording-package-actor:' || $1,0))`, c.ActorID); err != nil {
		return c, err
	}
	old, err := scanCapture(tx.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM recording_captures WHERE create_key=$1`, c.CreateKey))
	if err == nil {
		if old.ActorID != c.ActorID || old.RecordingID != c.RecordingID || old.BroadcastEpoch != c.BroadcastEpoch {
			return c, assets.ErrConflict
		}
		if err = readCaptureObjects(ctx, tx, &old); err != nil {
			return c, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT published_revision,published_sequence,published_media_end,last_advanced_at,ended_at,ended AND published_revision=revision FROM recording_live WHERE capture_id=$1`, old.ID).Scan(&old.Progress.Revision, &old.Progress.LastSequence, &old.Progress.MediaEndSeconds, &old.Progress.LastAdvancedAt, &old.Progress.EndedAt, &old.Progress.Ended); err != nil {
			return c, err
		}
		return old, tx.Commit()
	}
	if !errors.Is(err, assets.ErrNotFound) {
		return c, err
	}
	var active int
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM recording_captures WHERE actor_id=$1 AND ((package_id IS NOT NULL AND EXISTS(SELECT 1 FROM recording_packages p WHERE p.id=recording_captures.package_id AND p.state IN ('freezing','validating'))) OR (package_id IS NULL AND state='uploading' AND expires_at>clock_timestamp())))+(SELECT count(*) FROM recording_packages WHERE actor_id=$1 AND (state IN ('freezing','validating') OR (state='uploading' AND expires_at>clock_timestamp())) AND NOT EXISTS(SELECT 1 FROM recording_captures c WHERE c.package_id=recording_packages.id))`, c.ActorID).Scan(&active)
	if err != nil {
		return c, err
	}
	if active >= 2 {
		return c, assets.ErrConflict
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_packages WHERE recording_id=$1 AND ($2=0 OR broadcast_epoch=0 OR state NOT IN ('failed','expired')) UNION ALL SELECT 1 FROM recording_sources WHERE recording_id=$1)`, c.RecordingID, c.BroadcastEpoch).Scan(&exists)
	if err != nil {
		return c, err
	}
	if exists {
		return c, assets.ErrConflict
	}
	var legacyExists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_captures WHERE recording_id=$1 AND ($2=0 OR broadcast_epoch=0))`, c.RecordingID, c.BroadcastEpoch).Scan(&legacyExists); err != nil {
		return c, err
	}
	if legacyExists {
		return c, assets.ErrConflict
	}
	if c.BroadcastEpoch > 0 {
		if s.broadcastObjects == nil {
			return c, errors.New("broadcast policy storage unavailable")
		}
		var previousEpoch int64
		var bound bool
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(epoch),0),EXISTS(SELECT 1 FROM recording_broadcast_ranges b JOIN recording_captures c ON c.id=b.capture_id WHERE b.recording_id=$1 AND (b.start_sequence IS NOT NULL OR c.terminal_at IS NULL)) FROM recording_broadcast_ranges WHERE recording_id=$1`, c.RecordingID).Scan(&previousEpoch, &bound); err != nil {
			return c, err
		}
		if bound || c.BroadcastEpoch != previousEpoch+1 {
			return c, assets.ErrConflict
		}
	}
	if c.TerminalAt != nil || c.State != "uploading" {
		c.Recovery.Active = false
	}
	receipts, err := json.Marshal(c.Receipts)
	if err != nil {
		return c, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO recording_captures(id,actor_id,recording_id,create_key,state,created_at,expires_at,receipts,broadcast_epoch,segment_frames,recovery_version) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, c.ID, c.ActorID, c.RecordingID, c.CreateKey, c.State, c.CreatedAt, c.ExpiresAt, receipts, c.BroadcastEpoch, captureSegmentFrames(c), c.Recovery.Version)
	if err != nil {
		return c, mapCollectionError(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO recording_live(capture_id) VALUES($1)`, c.ID); err != nil {
		return c, err
	}
	if c.BroadcastEpoch > 0 {
		policy := assets.RecordingBroadcastRange{MemberState: "blocked", RecordingID: c.RecordingID, Epoch: c.BroadcastEpoch, RangeRevision: 1}
		if _, err = tx.ExecContext(ctx, `INSERT INTO recording_broadcast_ranges(capture_id,recording_id,epoch,range_revision) VALUES($1,$2,$3,1)`, c.ID, c.RecordingID, c.BroadcastEpoch); err != nil {
			return c, err
		}
		if err = s.broadcastObjects.PutBroadcastRange(ctx, c.ID, broadcastRangeJSON(policy)); err != nil {
			return c, err
		}
	}
	return c, tx.Commit()
}
func (s *RecordingCaptureStore) GetCapture(ctx context.Context, id string) (assets.RecordingCapture, error) {
	if c, observed, err := s.observeUploadingCapture(ctx, id, "", 0); observed || err != nil {
		return c, err
	}
	return s.UpdateCapture(ctx, id, func(*assets.RecordingCapture) error { return nil })
}

func (s *RecordingCaptureStore) ObserveCapture(ctx context.Context, id, cursor string, limit int) (assets.RecordingCapture, error) {
	if limit < 1 || limit > 1000 {
		return assets.RecordingCapture{}, assets.ErrInvalidInput
	}
	if c, observed, err := s.observeUploadingCapture(ctx, id, cursor, limit); observed || err != nil {
		return c, err
	}
	return s.GetCapture(ctx, id)
}

// Status reads share a committed snapshot; grants and mutations keep their fences.
func (s *RecordingCaptureStore) observeUploadingCapture(ctx context.Context, id, cursor string, limit int) (assets.RecordingCapture, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return assets.RecordingCapture{}, false, err
	}
	defer tx.Rollback()
	columns := captureColumns
	if limit > 0 {
		columns = captureObservationColumns
	}
	c, err := scanCapture(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM recording_captures WHERE id=$1`, id))
	if err != nil {
		return c, false, err
	}
	if c.State != "uploading" || c.PackageID != nil || c.TerminalAt != nil || !time.Now().Before(c.ExpiresAt) {
		return c, false, nil
	}
	var deleted bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_deletions WHERE recording_id=$1)`, c.RecordingID).Scan(&deleted); err != nil || deleted {
		return c, false, err
	}
	if c.Recovery.Active {
		policy, err := scanBroadcastRange(tx.QueryRowContext(ctx, `SELECT `+broadcastRangeColumns+` FROM recording_broadcast_ranges WHERE capture_id=$1`, c.ID))
		if err != nil {
			return c, false, err
		}
		if policy == nil || policy.Epoch != c.BroadcastEpoch || policy.MemberState != "live" || policy.Revoked || policy.EndSequenceExclusive != nil {
			return c, false, nil
		}
	}
	if limit == 0 {
		if err = readCaptureObjects(ctx, tx, &c); err != nil {
			return c, false, err
		}
	} else {
		count := limit + 1
		if cursor != "" {
			count++
		}
		rows, err := tx.QueryContext(ctx, `SELECT path,size_bytes,sha256,state FROM recording_capture_objects WHERE capture_id=$1 AND path COLLATE "C">=$2 COLLATE "C" ORDER BY path COLLATE "C" LIMIT $3`, id, cursor, count)
		if err != nil {
			return c, false, err
		}
		c.Objects = []assets.RecordingCaptureObject{}
		for rows.Next() {
			var object assets.RecordingCaptureObject
			if err = rows.Scan(&object.Path, &object.SizeBytes, &object.SHA256, &object.State); err != nil {
				rows.Close()
				return c, false, err
			}
			c.Objects = append(c.Objects, object)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c, false, err
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT published_revision,published_sequence,published_media_end,last_advanced_at,ended_at,ended AND published_revision=revision,read_grant_until FROM recording_live WHERE capture_id=$1`, c.ID).Scan(&c.Progress.Revision, &c.Progress.LastSequence, &c.Progress.MediaEndSeconds, &c.Progress.LastAdvancedAt, &c.Progress.EndedAt, &c.Progress.Ended, &c.ReadGrantUntil)
	if err != nil {
		return c, false, err
	}
	return c, true, tx.Commit()
}

func (s *RecordingCaptureStore) UpdateCapture(ctx context.Context, id string, fn func(*assets.RecordingCapture) error) (assets.RecordingCapture, error) {
	return s.updateCapture(ctx, id, func(_ *sql.Tx, c *assets.RecordingCapture) error { return fn(c) })
}

func (s *RecordingCaptureStore) WithCaptureGrant(ctx context.Context, id string, fn func(*assets.RecordingCapture, assets.RecordingBroadcastReader) error) (assets.RecordingCapture, error) {
	var epoch int64
	started := time.Now()
	err := s.db.QueryRowContext(ctx, `SELECT broadcast_epoch FROM recording_captures WHERE id=$1`, id).Scan(&epoch)
	diagnostics.Default.Observe(diagnostics.GrantSQL, started, err)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return assets.RecordingCapture{}, assets.ErrNotFound
		}
		return assets.RecordingCapture{}, err
	}
	var authority []byte
	if epoch > 0 {
		if s.broadcastObjects == nil {
			return assets.RecordingCapture{}, errors.New("broadcast policy storage unavailable")
		}
		var err error
		started = time.Now()
		authority, err = s.broadcastObjects.ReadBroadcastRange(ctx, id)
		diagnostics.Default.Observe(diagnostics.GrantAuthority, started, err)
		if err != nil {
			return assets.RecordingCapture{}, err
		}
		if len(authority) == 0 {
			return assets.RecordingCapture{}, errors.New("broadcast authority unavailable")
		}
	}
	// Read remotely before locking, then compare with current transactional authority.
	// A concurrent revoke/delete must invalidate the snapshot before signing.
	if c, handled, err := s.withActiveCaptureGrant(ctx, id, authority, fn); handled || err != nil {
		return c, err
	}
	return s.updateCapture(ctx, id, func(tx *sql.Tx, c *assets.RecordingCapture) error {
		return fn(c, broadcastReader{query: tx, broadcastObjects: s.broadcastObjects, authority: authority})
	})
}

func (s *RecordingCaptureStore) updateCapture(ctx context.Context, id string, fn func(*sql.Tx, *assets.RecordingCapture) error) (assets.RecordingCapture, error) {
	var c assets.RecordingCapture
	started := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	diagnostics.Default.Observe(diagnostics.CaptureBegin, started, err)
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	// Owner lock fences CMS deletion before taking the capture row lock. No
	// network/provider operation can race a tombstone or a competing seal.
	var recording string
	err = tx.QueryRowContext(ctx, `SELECT recording_id FROM recording_captures WHERE id=$1`, id).Scan(&recording)
	if errors.Is(err, sql.ErrNoRows) {
		return c, assets.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	started = time.Now()
	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('recording-owner:' || $1,0))`, recording)
	diagnostics.Default.Observe(diagnostics.CaptureOwnerLock, started, err)
	if err != nil {
		return c, err
	}
	started = time.Now()
	c, err = scanCapture(tx.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM recording_captures WHERE id=$1 FOR UPDATE`, id))
	diagnostics.Default.Observe(diagnostics.CaptureRow, started, err)
	if err != nil {
		return c, err
	}
	if err = readCaptureObjects(ctx, tx, &c); err != nil {
		return c, err
	}
	if c.PackageID != nil && c.State != "aborted" && c.State != "failed" && c.State != "expired" {
		var state string
		err = tx.QueryRowContext(ctx, `SELECT state FROM recording_packages WHERE id=$1`, *c.PackageID).Scan(&state)
		if err != nil {
			return c, err
		}
		c.State = state
		if state == "ready" {
			// Full package validation proves every declared object, unlike confirm's
			// size evidence. Keep the resumable object projection consistent.
			if _, err = tx.ExecContext(ctx, `UPDATE recording_capture_objects SET state='verified' WHERE capture_id=$1 AND state<>'verified'`, c.ID); err != nil {
				return c, err
			}
			for i := range c.Objects {
				c.Objects[i].State = "verified"
			}
		}

		if state == "failed" || state == "expired" {
			at := time.Now().UTC()
			reason := "package_" + state
			if c.TerminalAt == nil {
				c.TerminalAt = &at
				c.TerminalReason = &reason
			}
		}
	}
	var deleted bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_deletions WHERE recording_id=$1)`, recording).Scan(&deleted); err != nil {
		return c, err
	}
	if deleted {
		c.State = "expired"
		at := time.Now().UTC()
		reason := "recording_deleted"
		if c.TerminalAt == nil {
			c.TerminalAt = &at
			c.TerminalReason = &reason
		}
	}
	if (c.State == "uploading" || c.State == "freezing" || c.State == "validating") && !time.Now().Before(c.ExpiresAt) {
		c.State = "expired"
		at := c.ExpiresAt
		reason := "capture_expired"
		c.TerminalAt = &at
		c.TerminalReason = &reason
	}
	started = time.Now()
	err = tx.QueryRowContext(ctx, `SELECT published_revision,published_sequence,published_media_end,last_advanced_at,ended_at,ended AND published_revision=revision,read_grant_until FROM recording_live WHERE capture_id=$1 FOR UPDATE`, c.ID).Scan(&c.Progress.Revision, &c.Progress.LastSequence, &c.Progress.MediaEndSeconds, &c.Progress.LastAdvancedAt, &c.Progress.EndedAt, &c.Progress.Ended, &c.ReadGrantUntil)
	diagnostics.Default.Observe(diagnostics.CaptureLiveRow, started, err)
	if err != nil {
		return c, err
	}
	// Older binaries can end/revoke a range without clearing the additive recovery
	// columns. Recheck durable range authority under the same capture lock.
	if c.Recovery.Active {
		policy, policyErr := scanBroadcastRange(tx.QueryRowContext(ctx, `SELECT `+broadcastRangeColumns+` FROM recording_broadcast_ranges WHERE capture_id=$1`, c.ID))
		if policyErr != nil {
			return c, policyErr
		}
		if policy == nil || policy.Epoch != c.BroadcastEpoch || policy.MemberState != "live" || policy.Revoked || policy.EndSequenceExclusive != nil {
			c.Recovery.Active = false
		}
	}
	previousObjects := make(map[string]assets.RecordingCaptureObject, len(c.Objects))
	for _, o := range c.Objects {
		previousObjects[o.Path] = o
	}
	previousCutoff := c.IdleEndSequenceExclusive
	previousPackage := c.PackageID
	started = time.Now()
	err = fn(tx, &c)
	diagnostics.Default.Observe(diagnostics.CaptureCallback, started, err)
	if err != nil {
		return c, err
	}
	if previousPackage == nil && c.PackageID != nil {
		if c.Inventory == nil || c.State != "freezing" {
			return c, assets.ErrInvalidInput
		}
		size, err := assets.ValidateRecordingInventory(*c.Inventory)
		if err != nil {
			return c, err
		}
		data, err := json.Marshal(c.Inventory)
		if err != nil {
			return c, err
		}
		var accepted time.Time
		for _, r := range c.Receipts {
			if r.Receipt.Operation == "seal" {
				accepted = r.Receipt.AcceptedAt
			}
		}
		if accepted.IsZero() {
			return c, assets.ErrInvalidInput
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO recording_packages(`+recordingPackageColumns+`,completed_at,broadcast_epoch) VALUES($1,$1,'hhc-web-api',$2,$3,$4,'freezing',$5,$6,$7,$8,$9,$10)`, c.ID, c.ActorID, c.RecordingID, "capture:"+c.ID, size, c.CreatedAt, c.ExpiresAt, data, accepted, c.BroadcastEpoch)
		if err != nil {
			return c, mapCollectionError(err)
		}
	}
	if c.PackageID != nil && (c.State == "aborted" || c.State == "expired" || c.State == "failed") {
		if _, err = tx.ExecContext(ctx, `SELECT slot FROM recording_processing_slots WHERE job_id=$1 FOR UPDATE`, c.ID); err != nil {
			return c, err
		}
		// Validation may have committed while this transaction waited for the
		// slot. Lock the package second and recheck before committing a terminal
		// receipt; an earlier ready commit must never coexist with abort.
		var authoritativeState string
		if err = tx.QueryRowContext(ctx, `SELECT state FROM recording_packages WHERE id=$1 FOR UPDATE`, c.ID).Scan(&authoritativeState); err != nil {
			return c, err
		}
		if authoritativeState == "ready" && c.State == "aborted" {
			return c, assets.ErrConflict
		}
		state := "failed"
		if c.State == "expired" {
			state = "expired"
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_packages SET state=$2,claim_id=NULL,claimed_until=NULL,cleanup_after=clock_timestamp() WHERE id=$1 AND state <> 'ready'`, c.ID, state); err != nil {
			return c, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_package_attempts SET state='abandoned',finished_at=clock_timestamp() WHERE package_id=$1 AND state='processing'`, c.ID); err != nil {
			return c, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_processing_slots SET job_id=NULL,claim_id=NULL,leased_until=NULL WHERE job_id=$1`, c.ID); err != nil {
			return c, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE recording_live SET read_grant_until=$2 WHERE capture_id=$1 AND read_grant_until IS DISTINCT FROM $2::timestamptz`, c.ID, c.ReadGrantUntil); err != nil {
		return c, err
	}
	if c.TerminalAt != nil || c.State != "uploading" {
		c.Recovery.Active = false
	}
	receipts, err := json.Marshal(c.Receipts)
	if err != nil {
		return c, err
	}
	var inventory any
	if c.Inventory != nil {
		data, err := json.Marshal(c.Inventory)
		if err != nil {
			return c, err
		}
		inventory = data
	}
	_, err = tx.ExecContext(ctx, `UPDATE recording_captures SET state=$2,declared_bytes=$3,declared_objects=$4,receipts=$5,package_id=$6,inventory=$7,terminal_at=$8,terminal_reason=$9,last_media_confirmed_at=$10,idle_end_sequence_exclusive=$11,recovery_version=$12,recovery_active=$13,recovery_activation_at=$14,recovery_baseline_end=$15,recovery_segment_ns=$16,recovery_common_end=$17,recovery_common_accepted_at=$18,recovery_deadline=$19 WHERE id=$1
 AND (state,declared_bytes,declared_objects,receipts,package_id,inventory,terminal_at,terminal_reason,last_media_confirmed_at,idle_end_sequence_exclusive,recovery_version,recovery_active,recovery_activation_at,recovery_baseline_end,recovery_segment_ns,recovery_common_end,recovery_common_accepted_at,recovery_deadline)
 IS DISTINCT FROM ($2,$3,$4,$5::jsonb,$6,$7::jsonb,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`, id, c.State, c.DeclaredBytes, c.DeclaredObjects, receipts, c.PackageID, inventory, c.TerminalAt, c.TerminalReason, c.LastMediaConfirmedAt, c.IdleEndSequenceExclusive, c.Recovery.Version, c.Recovery.Active, c.Recovery.ActivationAt, c.Recovery.BaselineEnd, c.Recovery.SegmentDuration, c.Recovery.CommonEnd, c.Recovery.LastCommonConfirmedAt, c.Recovery.Deadline)
	if err != nil {
		return c, err
	}
	for _, o := range c.Objects {
		if old, ok := previousObjects[o.Path]; ok && old == o {
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO recording_capture_objects(capture_id,path,size_bytes,sha256,state) VALUES($1,$2,$3,$4,$5) ON CONFLICT(capture_id,path) DO UPDATE SET state=EXCLUDED.state WHERE recording_capture_objects.size_bytes=EXCLUDED.size_bytes AND recording_capture_objects.sha256=EXCLUDED.sha256`, id, o.Path, o.SizeBytes, o.SHA256, o.State)
		if err != nil {
			return c, err
		}
	}
	started = time.Now()
	err = tx.Commit()
	diagnostics.Default.Observe(diagnostics.CaptureCommit, started, err)
	if err == nil && previousCutoff == nil && c.IdleEndSequenceExclusive != nil {
		var deadline time.Time
		if c.Recovery.Deadline != nil {
			deadline = *c.Recovery.Deadline
		}
		diagnostics.Default.Transition(ctx, diagnostics.IdleCutoffCommitted, c.ID, c.BroadcastEpoch, 0, *c.IdleEndSequenceExclusive, deadline)
	}
	return c, err
}

var _ assets.RecordingCaptureRepository = (*RecordingCaptureStore)(nil)

func captureSegmentFrames(c assets.RecordingCapture) int {
	if c.SegmentFrames == 0 {
		return 900
	}
	return c.SegmentFrames
}
