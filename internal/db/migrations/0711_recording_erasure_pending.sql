-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run whose recordings an erasure has fenced (0133's recording_erasures) but not yet confirmed deleted from the
-- recording store. The erasure inserts the row with the fence and deletes it once the store's deletion succeeded.
-- While it stays, the run history retention sweep keeps the creator on the run's tombstone (0411), so a retry of the
-- erasure still finds the run and deletes what the failed pass left.
--
-- An existing fence on a run still kept gets a row: an older release wrote the fence before the deletion and kept no
-- record of whether that deletion finished, so it is taken as owed. Its tombstone then keeps the creator until that
-- person's recordings are erased again, which finishes it. A fence whose run an older retention sweep already deleted
-- gets none: if its tombstone still names the creator, a retry finds it anyway; if the sweep wrote it with no creator,
-- nothing records whose run it was. A fence key that is no kept run's id matches nothing. Re-runnable: a rerun takes
-- every kept fenced run as owed again, which a retry clears.
CREATE TABLE IF NOT EXISTS recording_erasure_pending (
    run_id    UUID        PRIMARY KEY,
    marked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO recording_erasure_pending (run_id, marked_at)
SELECT r.id, e.erased_at FROM recording_erasures e JOIN agent_runs r ON r.id::text = e.run_id
ON CONFLICT (run_id) DO NOTHING;

-- The app role is granted the new table here, found from the catalog and never by name: every role that may
-- update agent_runs, bar its owner, gets the table.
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
        EXECUTE format('GRANT SELECT, INSERT, DELETE ON recording_erasure_pending TO %I', r.rolname);
    END LOOP;
END
$mig$;
