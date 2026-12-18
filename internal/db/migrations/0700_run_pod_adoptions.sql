-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The terms of a run that adopts a pod Wardyn released: one row per such run, written with the run, binding one pod.
CREATE TABLE IF NOT EXISTS run_pod_adoptions (
    run_id        uuid PRIMARY KEY REFERENCES agent_runs(id) ON DELETE CASCADE,
    namespace     text NOT NULL CHECK (namespace ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'),
    ticket_sha256 bytea NOT NULL CHECK (octet_length(ticket_sha256) = 32),
    containers    jsonb NOT NULL CHECK (jsonb_typeof(containers) = 'array' AND jsonb_array_length(containers) BETWEEN 1 AND 16),
    pod_name      text,
    pod_uid       text,
    bound_at      timestamptz,
    refusal       text,
    CHECK ((pod_uid IS NULL) = (bound_at IS NULL))
);

-- Split-role installs: the app role writes this table at create, so every role that may update agent_runs gets the same.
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_pod_adoptions TO %I', r.rolname);
    END LOOP;
END
$mig$;
