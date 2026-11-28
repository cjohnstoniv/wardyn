-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The runs that were live when this upgrade ran, as unknown holders of every drive storage object.
--
-- drive_object_holds (0418) records the objects a run is dispatched with, but a run that was already live before it
-- has no row there and nothing else records which objects it mounted. This table lists those runs by id: one row for
-- every run that had not ended when this migration ran (the supported upgrade runs it with the old writers stopped).
-- A reclaim of any object is refused while a listed run has not ended; a run created afterwards is never listed and
-- is checked per object, as before. The snapshot is the run's id and not a comparison of clock readings, so a clock
-- moved backwards cannot make an older run look newer. The row goes with its run (ON DELETE CASCADE) and is never
-- written again.
--
-- Nobody but the owner keeps anything the table was created with, as 0427 does for windows_licence_leases: a split-role
-- install's ALTER DEFAULT PRIVILEGES (or a blanket GRANT on every table) hands the app role INSERT, UPDATE and DELETE
-- on a new table, and a role that could delete a live run's row could lift the refusal. Then the roles that write
-- user_drives (every role but the owner holding UPDATE on it) are granted SELECT alone. A role without it makes every
-- reclaim refuse.
CREATE TABLE IF NOT EXISTS drive_reclaim_unknown_holders (
    run_id      UUID        PRIMARY KEY REFERENCES agent_runs (id) ON DELETE CASCADE,
    snapshot_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO drive_reclaim_unknown_holders (run_id)
SELECT id FROM agent_runs
 WHERE state IN ('QUEUED', 'PENDING', 'STARTING', 'RUNNING', 'WAITING_FOR_CONFIRMATION')
ON CONFLICT DO NOTHING;

DO $mig$
DECLARE
    r record;
BEGIN
    REVOKE ALL ON drive_reclaim_unknown_holders FROM PUBLIC;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'drive_reclaim_unknown_holders'::regclass
           AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('REVOKE ALL ON drive_reclaim_unknown_holders FROM %I', r.rolname);
    END LOOP;
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'user_drives'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT ON drive_reclaim_unknown_holders TO %I', r.rolname);
    END LOOP;
END
$mig$;
