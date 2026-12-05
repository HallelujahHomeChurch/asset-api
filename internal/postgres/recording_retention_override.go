package postgres

import (
	"context"
	"database/sql"
	"errors"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/auditclient"
)

// All successful sweeps are durable. Expiry or a missing object row alone
// cannot establish that a provider has accepted every published media delete.
const packageMediaCleaned = `(p.storage_verified_at IS NOT NULL AND ` + packageCleanupReceipts + `)`

const packageCleanupReceipts = `(p.media_cleaned_at IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM recording_sources s WHERE s.package_id=p.id AND s.original_cleaned_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM recording_covers c WHERE c.package_id=p.id AND c.media_cleaned_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM recording_live l WHERE l.capture_id=p.id AND (l.media_cleaned_at IS NULL OR NOT l.broadcast_retired AND EXISTS(SELECT 1 FROM recording_broadcast_ranges b WHERE b.capture_id=p.id)))
 AND NOT EXISTS(SELECT 1 FROM recording_live_covers c WHERE c.scope=p.id AND c.media_cleaned_at IS NULL))`

func readRecordingRetentionStates(ctx context.Context, tx *sql.Tx, ids []string) ([]assets.RecordingRetentionState, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !assets.ValidRecordingID(id) || seen[id] {
			return nil, assets.ErrInvalidInput
		}
		seen[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.id,COALESCE(o.permanent,false),COALESCE(o.version,0),
 COALESCE((SELECT bool_and(`+packageMediaCleaned+`) FROM recording_packages p WHERE p.recording_id=r.id AND (p.ready_at IS NOT NULL OR p.state IN ('uploading','freezing','validating'))),false)
 AND NOT EXISTS(SELECT 1 FROM recording_sources s WHERE s.recording_id=r.id AND (s.state IN ('uploading','finalizing','queued','processing') OR (s.state='failed' AND s.processing_error='retry' AND s.processing_attempts<3 AND s.retry_until>now())))
 AND NOT EXISTS(SELECT 1 FROM recording_captures c WHERE c.recording_id=r.id AND c.state IN ('uploading','freezing','validating') AND c.package_id IS NULL)
 FROM unnest($1::text[]) r(id) LEFT JOIN recording_retention_overrides o ON o.recording_id=r.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]assets.RecordingRetentionState, 0, len(ids))
	for rows.Next() {
		var item assets.RecordingRetentionState
		if err := rows.Scan(&item.RecordingID, &item.PermanentRetention, &item.RetentionVersion, &item.MediaCleaned); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *RecordingPackageStore) SetRecordingRetention(ctx context.Context, id string, in assets.SetRecordingRetentionInput) (assets.RecordingRetentionState, error) {
	state := assets.RecordingRetentionState{RecordingID: id}
	if !assets.ValidRecordingID(id) || in.PermanentRetention == nil || (in.ExpectedRetentionVersion != nil && *in.ExpectedRetentionVersion < 0) {
		return state, assets.ErrInvalidInput
	}
	actor, ok := auditclient.ProvenanceFromContext(ctx)
	if !ok || (actor.ActorType != "user" && actor.ActorType != "service") || !auditclient.ValidUserRequest(actor.ActorID, actor.RequestID) {
		return state, assets.ErrForbidden
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return state, err
	}
	defer tx.Rollback()
	// Same exclusive policy fence as a global change. Ready publication,
	// grant issuance and provider cleanup hold the matching shared fence.
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(`+retentionLock+`)`).Scan(&locked); err != nil {
		return state, err
	}
	if !locked {
		return state, assets.ErrConflict
	}
	if err := checkRecordingNotDeleted(ctx, tx, id); err != nil {
		return state, err
	}
	if in.PackageID != "" {
		var valid bool
		err = tx.QueryRowContext(ctx, `SELECT state IN ('uploading','freezing','validating') OR (state='ready' AND media_expires_at>clock_timestamp()) FROM recording_packages WHERE id=$1 AND recording_id=$2 AND owner_service='hhc-web-api'`, in.PackageID, id).Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return state, assets.ErrNotFound
		}
		if err != nil {
			return state, err
		}
		if !valid {
			return state, assets.ErrConflict
		}
	}
	if in.SourceID != "" {
		var ok bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_sources WHERE id=$1 AND recording_id=$2 AND owner_service='hhc-web-api')`, in.SourceID, id).Scan(&ok); err != nil {
			return state, err
		}
		if !ok {
			return state, assets.ErrNotFound
		}
	}
	items, err := readRecordingRetentionStates(ctx, tx, []string{id})
	if err != nil {
		return state, err
	}
	state = items[0]
	if state.MediaCleaned {
		return state, assets.ErrConflict
	}
	if state.PermanentRetention != *in.PermanentRetention {
		if in.ExpectedRetentionVersion != nil && state.RetentionVersion != *in.ExpectedRetentionVersion {
			return state, assets.ErrConflict
		}
		// A cover or live sweep may have fenced expiry first. Never extend an
		// already expired published package, even when called without packageId.
		var unavailable bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recording_packages WHERE recording_id=$1 AND ready_at IS NOT NULL AND state='ready' AND media_expires_at<=clock_timestamp()) OR
  (EXISTS(SELECT 1 FROM recording_packages WHERE recording_id=$1 AND ready_at IS NOT NULL) AND NOT EXISTS(SELECT 1 FROM recording_packages WHERE recording_id=$1 AND state IN ('ready','uploading','freezing','validating')))`, id).Scan(&unavailable); err != nil {
			return state, err
		}
		if unavailable {
			return state, assets.ErrConflict
		}
		if err = tx.QueryRowContext(ctx, `INSERT INTO recording_retention_overrides(recording_id,permanent,version) VALUES($1,$2,1) ON CONFLICT(recording_id) DO UPDATE SET permanent=EXCLUDED.permanent,version=recording_retention_overrides.version+1,reset_at=CASE WHEN NOT EXCLUDED.permanent THEN clock_timestamp() END RETURNING permanent,version`, id, *in.PermanentRetention).Scan(&state.PermanentRetention, &state.RetentionVersion); err != nil {
			return state, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO recording_retention_changes(recording_id,version,permanent,actor_type,actor_id,request_id) VALUES($1,$2,$3,$4,$5,$6)`, id, state.RetentionVersion, state.PermanentRetention, actor.ActorType, actor.ActorID, actor.RequestID); err != nil {
			return state, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_packages SET media_expires_at=recording_media_expiry(recording_id,completed_at,ready_at),retention_revision=(SELECT revision FROM recording_retention_policy WHERE singleton),cleanup_after=clock_timestamp() WHERE recording_id=$1 AND state='ready'`, id); err != nil {
			return state, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recording_covers c SET expires_at=p.media_expires_at FROM recording_packages p WHERE p.recording_id=$1 AND c.package_id=p.id AND p.state='ready' AND c.state<>'expired'`, id); err != nil {
			return state, err
		}
	}
	if in.PackageID != "" {
		err = tx.QueryRowContext(ctx, `SELECT NULLIF(media_expires_at,recording_unbounded_deadline()),retention_revision FROM recording_packages WHERE id=$1 AND state='ready'`, in.PackageID).Scan(&state.MediaExpiresAt, &state.RetentionRevision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return state, err
		}
	}
	return state, tx.Commit()
}
