-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run's recording seal: the part its recorder marked as the last of its cast, or NULL while the cast is open (the
-- server opens it before it starts the run's agent). epoch names the state: every seal and every reopening takes a new
-- one. Once a run is sealed at a part, a later part is refused, so the recording can no longer grow, and an upload that
-- was checked under one epoch and commits under another belongs to a cast sealed or replaced meanwhile.
CREATE TABLE IF NOT EXISTS run_recording_seals (
    run_id     uuid PRIMARY KEY REFERENCES agent_runs(id) ON DELETE CASCADE,
    final_part integer CHECK (final_part >= 1),
    epoch      uuid NOT NULL,
    changed_at timestamptz NOT NULL DEFAULT now()
);

-- The epoch of the sealed recording that recording-derived output was read from, every part up to the sealed one
-- joined; NULL for any other row, and for a row written before this column.
ALTER TABLE run_outputs ADD COLUMN IF NOT EXISTS recording_seal uuid;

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
