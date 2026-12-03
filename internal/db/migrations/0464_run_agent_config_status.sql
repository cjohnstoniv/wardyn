-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- run_agent_config_status: what a run's launcher installed from the drives the run asked to take agent config from,
-- one row per run, deleted with the run. state is requested (dispatch named drives in WARDYN_AGENT_CONFIG_DIRS),
-- reported (the launcher's ~/.wardyn/agent-config.json was read once) or not_reported (the run ended with no file that
-- decodes read: an older image, a launcher that never reached the step, or a home other than the one read).
-- requested holds the drive paths asked for, drives the launcher's outcome per drive, and last_read what the latest
-- read of a requested row found ('' none yet, missing, invalid or unreachable), kept as a not_reported row's reason.
-- audited is set once a settled row's run.agent_config.load is durably recorded; until then the sweep records it again.
-- The file is the sandbox's own word, written by the agent's user in its home: a hint bounded by decoding, never proof.
--
-- Grants as 0422: every role but the owner that holds UPDATE on agent_runs gets SELECT, INSERT, UPDATE, DELETE.
-- The table alters nothing existing.
CREATE TABLE IF NOT EXISTS run_agent_config_status (
    run_id      UUID        PRIMARY KEY REFERENCES agent_runs (id) ON DELETE CASCADE,
    state       TEXT        NOT NULL CHECK (state IN ('requested', 'reported', 'not_reported')),
    requested   JSONB       NOT NULL DEFAULT '[]',
    drives      JSONB       NOT NULL DEFAULT '[]',
    last_read   TEXT        NOT NULL DEFAULT '' CHECK (last_read IN ('', 'missing', 'invalid', 'unreachable')),
    observed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    audited     BOOLEAN     NOT NULL DEFAULT false
);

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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_agent_config_status TO %I', r.rolname);
    END LOOP;
END
$mig$;
