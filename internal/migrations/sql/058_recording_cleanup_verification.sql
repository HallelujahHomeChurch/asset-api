ALTER TABLE recording_live ADD COLUMN broadcast_retired boolean NOT NULL DEFAULT false;
ALTER TABLE recording_packages
 ADD COLUMN storage_verified_at timestamptz,
 ADD COLUMN storage_verify_after timestamptz NOT NULL DEFAULT now();

CREATE INDEX recording_package_storage_verification_idx
 ON recording_packages (storage_verify_after,id)
 WHERE state='expired' AND media_cleaned_at IS NOT NULL AND storage_verified_at IS NULL;

-- An older API unconditionally publishes to R2 after updating this row.
-- Fence it before provider I/O during a rolling deployment or rollback. Only
-- the DB-only denial path can acknowledge a later revocation after retirement.
CREATE FUNCTION guard_retired_broadcast_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS (SELECT 1 FROM recording_live WHERE capture_id=OLD.capture_id AND broadcast_retired)
    AND (current_setting('hhc.retired_broadcast_deny', true) IS DISTINCT FROM OLD.capture_id
         OR NOT NEW.revoked OR NEW.member_state <> 'blocked') THEN
  RAISE EXCEPTION 'broadcast storage retired' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_retired_broadcast BEFORE UPDATE ON recording_broadcast_ranges
 FOR EACH ROW EXECUTE FUNCTION guard_retired_broadcast_write();
