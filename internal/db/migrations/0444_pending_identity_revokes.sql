-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Run identities owed a revoke.
--
-- pending_identity_revokes holds a run identity the server minted for a run whose row was then refused, so no run
-- row holds it and no run end revokes it. The row is written before the server's own revoke and deleted once a revoke
-- succeeds, so a server that stops between the two still leaves it. The run watcher retries each due row: a try sets
-- next_attempt_at forward first (its claim hold, longer after each try) and counts it in attempts. The table has no
-- link to agent_runs, since the run was never stored. No credential is stored: only the run id and its SPIFFE id.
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
