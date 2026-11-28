-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- run_pause_revokes: one row per stopped pause of a run whose credentials were revoked, keyed by the run and the
-- pause generation (its paused_at in microseconds). cut_at is when the run token lineage was cut; lineage_jti and
-- lineage_prev are the token ids (jti, never a token) the cut replaced, kept until lineage_revoke records how the
-- identity provider revoked them, so a failed revoke is retried for that generation without a second cut; revoked_at, set
-- once every step finished, completes the receipt with the Azure DevOps token outcome; leases_ended counts the
-- run-scoped approvals the pause ended, written in the statement that ends them. The receipt's credential counts are
-- read from run_pause_revoked_jtis, so a retry never loses or repeats one. A row also marks the run's lineage as
-- enforced at every internal door, and its generation as cut once: a later cut for the same generation changes no
-- row.
--
-- run_pause_revoked_jtis: every credential id a stopped pause revoked, with the generation that revoked it, its grant
-- kind and the target-side revoke state, so a later pause revokes only what was minted since. A row is claimed with
-- the id and time of its credential.revoke audit event before that event is written, and marked audited once the
-- event is accepted, so a retry writes the same event (the audit store keeps one row per id and time) and a refused
-- event is never skipped.
--
-- run_pause_owed_events: one approval.expire audit event owed per run-scoped approval a stopped pause ended, written
-- in the statement that ends it, with its fixed event id and time; written is set once the audit store accepted or
-- spooled the event, and a pause's receipt completes only when none is owed. No credential value is stored in any of
-- these tables. A run's rows go with it.
--
-- The app role is granted the tables here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on agent_runs, which the application writes, gets SELECT, INSERT and UPDATE on the three tables.
CREATE TABLE IF NOT EXISTS run_pause_revokes (
    run_id        UUID        NOT NULL REFERENCES agent_runs (id) ON DELETE CASCADE,
    pause_gen     BIGINT      NOT NULL,
    cut_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at    TIMESTAMPTZ,
    lineage_jti    TEXT       NOT NULL DEFAULT '',
    lineage_prev   TEXT       NOT NULL DEFAULT '',
    lineage_revoke TEXT       NOT NULL DEFAULT '',
    leases_ended  INT         NOT NULL DEFAULT 0,
    ado           TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, pause_gen)
);

CREATE TABLE IF NOT EXISTS run_pause_revoked_jtis (
    run_id        UUID   NOT NULL REFERENCES agent_runs (id) ON DELETE CASCADE,
    jti           TEXT   NOT NULL,
    pause_gen     BIGINT NOT NULL,
    kind          TEXT   NOT NULL DEFAULT '',
    target_revoke TEXT   NOT NULL DEFAULT '',
    event_id      UUID        NOT NULL,
    event_time    TIMESTAMPTZ NOT NULL,
    audited       BOOLEAN     NOT NULL DEFAULT false,
    PRIMARY KEY (run_id, jti)
);

CREATE TABLE IF NOT EXISTS run_pause_owed_events (
    run_id      UUID        NOT NULL REFERENCES agent_runs (id) ON DELETE CASCADE,
    approval_id UUID        NOT NULL,
    pause_gen   BIGINT      NOT NULL,
    event_id    UUID        NOT NULL,
    event_time  TIMESTAMPTZ NOT NULL,
    written     BOOLEAN     NOT NULL DEFAULT false,
    PRIMARY KEY (run_id, approval_id)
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_pause_revokes TO %I', r.rolname);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_pause_revoked_jtis TO %I', r.rolname);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_pause_owed_events TO %I', r.rolname);
    END LOOP;
END
$mig$;
