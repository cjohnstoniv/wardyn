-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Run inputs (features.run_inputs): bytes a caller uploads once and names in POST /runs "inputs", so a run's
-- input is not bound by the task's 32,000-character cap. A row is owned by the principal that uploaded it and
-- by no one else. run_id is NULL until a run create binds it, in the run's own insert transaction; an unbound
-- row expires at expires_at, and a bound row is deleted once its run is terminal. Only the run's own proxy reads
-- the bytes; no API returns them to a person.
--
-- agent_runs.input_count is how many inputs the run was created with. It outlives the rows, so a start finds an
-- input that was erased, deleted or expired and refuses rather than starting the task without it.
-- agent_runs.inputs_staged_at is when the server staged them in the sandbox, before the task started: a run with
-- inputs and no stamp has not been given them yet, and must not be left to a release without run inputs.
--
-- ADDITIVE ONLY. A downgrade stops reading both; see the CHANGELOG's rollback note.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS input_count SMALLINT NOT NULL DEFAULT 0
    CHECK (input_count BETWEEN 0 AND 4);
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS inputs_staged_at TIMESTAMPTZ;
CREATE TABLE IF NOT EXISTS run_inputs (
    id         UUID PRIMARY KEY,
    owner      TEXT NOT NULL CHECK (owner <> ''),
    name       TEXT NOT NULL CHECK (name ~ '^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$'),
    size       BIGINT NOT NULL CHECK (size BETWEEN 1 AND 8388608),
    sha256     TEXT NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    data       BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    run_id     UUID REFERENCES agent_runs (id) ON DELETE CASCADE,
    UNIQUE (run_id, name)
);
CREATE INDEX IF NOT EXISTS run_inputs_owner_unbound_idx ON run_inputs (owner) WHERE run_id IS NULL;
CREATE INDEX IF NOT EXISTS run_inputs_run_idx ON run_inputs (run_id) WHERE run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS run_inputs_expiry_idx ON run_inputs (expires_at) WHERE run_id IS NULL;
CREATE INDEX IF NOT EXISTS run_inputs_owner_idx ON run_inputs (owner);

-- The app role is granted the table here, found from the catalog and never by name: every role but the owner
-- that holds UPDATE on agent_runs gets SELECT, INSERT, UPDATE and DELETE on run_inputs. The new agent_runs
-- column needs no grant: those roles already hold table-level UPDATE on agent_runs.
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_inputs TO %I', r.rolname);
    END LOOP;
END
$mig$;
