-- The CMS recording exists before an uploader, source, capture or package.
CREATE TABLE recording_retention_overrides (
 recording_id text PRIMARY KEY,
 permanent boolean NOT NULL,
 version bigint NOT NULL CHECK(version > 0),
 reset_at timestamptz
);
CREATE TABLE recording_retention_changes (
 recording_id text NOT NULL REFERENCES recording_retention_overrides(recording_id),
 version bigint NOT NULL,
 permanent boolean NOT NULL,
 actor_type text NOT NULL CHECK(actor_type IN ('user','service')),
 actor_id text NOT NULL,
 request_id text NOT NULL,
 changed_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(recording_id,version)
);
ALTER TABLE recording_sources ADD COLUMN original_cleaned_at timestamptz;
ALTER TABLE recording_live_covers ADD COLUMN media_cleaned_at timestamptz;
ALTER TABLE recording_packages ADD COLUMN media_cleaned_at timestamptz;
ALTER TABLE recording_covers ADD COLUMN media_cleaned_at timestamptz;
ALTER TABLE recording_live ADD COLUMN media_cleaned_at timestamptz;
ALTER TABLE recording_live_attempts ADD COLUMN final_media_cleaned boolean NOT NULL DEFAULT false;

-- Keep existing SQL expiry checks valid across grants, derivatives and cleanup.
-- Older workers require a finite RFC3339 timestamp. Keep this internal
-- compatibility value out of package responses; the recording override owns
-- the actual retention mode.
CREATE FUNCTION recording_unbounded_deadline() RETURNS timestamptz
LANGUAGE sql IMMUTABLE AS $$ SELECT '9999-12-31 00:00:00+00'::timestamptz $$;

CREATE FUNCTION recording_media_expiry(rec text, completed timestamptz, ready timestamptz)
RETURNS timestamptz LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN o.permanent THEN recording_unbounded_deadline()
 ELSE GREATEST(o.reset_at,CASE WHEN p.activated_at IS NULL THEN ready ELSE completed END)
      + p.retention_days * interval '24 hours' END
 FROM recording_retention_policy p LEFT JOIN recording_retention_overrides o ON o.recording_id=rec
 WHERE singleton
$$;

-- Existing workers and a prior API revision may still publish or recalculate a
-- ready package during a rolling release. Apply an existing recording override
-- to those writes as well, preserving the same deadline across versions.
CREATE FUNCTION recording_apply_retention_override() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS (SELECT 1 FROM recording_retention_overrides WHERE recording_id=NEW.recording_id) THEN
   NEW.media_expires_at := recording_media_expiry(NEW.recording_id, NEW.completed_at, NEW.ready_at);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER recording_ready_override BEFORE INSERT OR UPDATE OF media_expires_at,state
 ON recording_packages FOR EACH ROW WHEN (NEW.state='ready')
 EXECUTE FUNCTION recording_apply_retention_override();
