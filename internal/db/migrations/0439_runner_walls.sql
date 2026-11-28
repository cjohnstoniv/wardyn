-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Walls for runs placed on a registered runner (#3860): one narrow-only document per runner. Additive only.
--
-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on runners, which the application writes, gets SELECT, INSERT, UPDATE and DELETE on runner_walls.
CREATE TABLE IF NOT EXISTS runner_walls (
    runner_id  UUID PRIMARY KEY REFERENCES runners(id) ON DELETE CASCADE,
    spec       JSONB NOT NULL,
    version    BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by TEXT NOT NULL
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
         WHERE c.oid = 'runners'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON runner_walls TO %I', r.rolname);
    END LOOP;
END
$mig$;
