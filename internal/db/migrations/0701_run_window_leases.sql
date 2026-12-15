-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The input lease of a Mac or local window, so every replica agrees who has the run's input.
--
-- run_window_leases is the one open Mac or local window of a run, kept only under WARDYN_HA: a row per
-- run naming the window's grant, its surface ('mac_window' or 'local_window'), the replica that serves
-- it, when it was taken, and when the lease lapses unless that replica renews it. The database's clock
-- decides expiry. A row is deleted with its run. It holds no person's name, so the namespace census and
-- person erasure have nothing to read here.
--
-- The app role is granted the table here, found from the catalog and never by name: every role but the
-- owner that holds DELETE on run_attach_leases gets SELECT, INSERT, UPDATE, DELETE, after every other
-- role loses what it held.
CREATE TABLE IF NOT EXISTS run_window_leases (
    run_id     UUID        PRIMARY KEY REFERENCES agent_runs(id) ON DELETE CASCADE,
    grant_id   UUID        NOT NULL,
    surface    TEXT        NOT NULL CHECK (surface IN ('mac_window', 'local_window')),
    replica    TEXT        NOT NULL,
    since      TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);

DO $mig$
DECLARE
    r record;
BEGIN
    REVOKE ALL ON run_window_leases FROM PUBLIC;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'run_window_leases'::regclass
           AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('REVOKE ALL ON run_window_leases FROM %I', r.rolname);
    END LOOP;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'run_attach_leases'::regclass
           AND a.privilege_type = 'DELETE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_window_leases TO %I', r.rolname);
    END LOOP;
END
$mig$;
