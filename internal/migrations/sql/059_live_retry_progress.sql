-- Additive operational evidence only. Existing workers can still read and
-- write recording_live without these fields during a rolling upgrade.
ALTER TABLE recording_live
 ADD COLUMN waiting_for_seal_sequence integer,
 ADD COLUMN retry_failures integer NOT NULL DEFAULT 0,
 ADD COLUMN retry_started_at timestamptz,
 ADD COLUMN retry_handoff_at timestamptz;
