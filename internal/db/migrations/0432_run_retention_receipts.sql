-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The count of runs the run-history retention sweep has deleted and not yet put in an audit row. One row, id 1.
-- Each deleting batch adds its count here in the same transaction as the delete and the tombstones, so a count
-- survives batch commits and a restart; the leader's receipt call appends the one run.retention.sweep audit row
-- for the whole count and sets pending_deleted back to 0 in ONE transaction, so a row is written once even when
-- the caller never saw the answer. receipts is the cursor: how many receipts were appended, moved only in the
-- transaction that appends one.
--
-- The app role is granted the table as 0411 grants run_history_tombstones: found from the catalog, every role but
-- the owner that holds UPDATE on agent_runs gets SELECT, INSERT and UPDATE.
CREATE TABLE IF NOT EXISTS run_retention_receipts (
    id              SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    pending_deleted BIGINT      NOT NULL DEFAULT 0 CHECK (pending_deleted >= 0),
    retention_sec   BIGINT      NOT NULL DEFAULT 0,
    receipts        BIGINT      NOT NULL DEFAULT 0,
    tick_id         UUID        NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000'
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_retention_receipts TO %I', r.rolname);
    END LOOP;
END
$mig$;
