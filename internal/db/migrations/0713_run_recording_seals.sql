-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The part a run's recorder marked as the last of its cast. Once a run is sealed at a part, a later part is
-- refused, so the recording can no longer grow.
CREATE TABLE IF NOT EXISTS run_recording_seals (
    run_id     uuid PRIMARY KEY REFERENCES agent_runs(id) ON DELETE CASCADE,
    final_part integer NOT NULL CHECK (final_part >= 1),
    sealed_at  timestamptz NOT NULL DEFAULT now()
);

-- How many parts of the recording the stored recording-derived output was read from; NULL for any other row,
-- and for a row written before this column.
ALTER TABLE run_outputs ADD COLUMN IF NOT EXISTS recording_parts_read integer;

-- Split-role installs: the app role writes this table on a recording upload, so every role that may update
-- agent_runs gets the same.
DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'agent_runs'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_recording_seals TO %I', r.rolname);
    END LOOP;
END
$mig$;
