-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Run identities owed a revoke.
--
-- pending_identity_revokes records that a run identity is owed a revoke, written before the server mints it, so no
-- identity exists without a record that outlives the server. The row is due only after a grace longer than the mint
-- and the run insert may take, and is deleted once the run row is stored (the run then owns its identity) or a
-- revoke succeeds; a refused insert makes it due at once and records the SPIFFE id. The run watcher takes each due
-- row: a try sets next_attempt_at forward first (its claim hold, longer after each try) and counts it in attempts,
-- and a row whose run row exists is deleted without a revoke. The table has no link to agent_runs, since the run
-- may never be stored. No credential is stored: only the run id and its SPIFFE id.
--
-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds DELETE on run_attach_leases gets SELECT, INSERT, UPDATE, DELETE, after every other role loses what it held.
CREATE TABLE IF NOT EXISTS pending_identity_revokes (
    run_id          UUID        PRIMARY KEY,
    spiffe_id       TEXT        NOT NULL DEFAULT '',
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS pending_identity_revokes_due ON pending_identity_revokes (next_attempt_at);

DO $mig$
DECLARE
    r record;
BEGIN
    REVOKE ALL ON pending_identity_revokes FROM PUBLIC;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'pending_identity_revokes'::regclass
           AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('REVOKE ALL ON pending_identity_revokes FROM %I', r.rolname);
    END LOOP;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'run_attach_leases'::regclass
           AND a.privilege_type = 'DELETE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON pending_identity_revokes TO %I', r.rolname);
    END LOOP;
END
$mig$;
