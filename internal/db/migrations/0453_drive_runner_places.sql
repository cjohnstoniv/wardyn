-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A drive kept on an organisation runner: an administrator's pre-provisioned claim (k8s_pvc_static) in one runs
-- namespace of one organisation Kubernetes runner. A run that attaches the drive goes to that runner, in that
-- namespace, or is refused. The API keeps one row per drive; the key leaves room for a list. Whatever
-- features.org_runner_drives says, every run that attaches a drive reads the table, and each wardynd reads it every
-- 10 seconds, so the application role needs the grant below from the upgrade on. No column names a person.
CREATE TABLE IF NOT EXISTS drive_runner_places (
    drive_id        UUID        NOT NULL REFERENCES user_drives(id) ON DELETE CASCADE,
    runner_id       UUID        NOT NULL REFERENCES runners(id),
    runs_namespace  TEXT        NOT NULL CHECK (runs_namespace <> ''),
    placed_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (drive_id, runner_id)
);

-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on runners gets SELECT, INSERT and DELETE (a place write deletes and inserts; nothing updates a row).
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
        EXECUTE format('GRANT SELECT, INSERT, DELETE ON drive_runner_places TO %I', r.rolname);
    END LOOP;
END
$mig$;
