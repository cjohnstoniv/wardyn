-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity's API token is warned once before it expires. api_tokens.expiry_warned_at is when the
-- expiry sweep wrote the token's service_identity.token.expiring audit row; the sweep sets it on the transaction
-- that writes the row and never warns a token that has it. NULL for every token not warned, and for every token
-- before this migration.
--
-- Adds one nullable column with no default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege for it: a new column on a table it already writes. An older server ignores the column.
ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS expiry_warned_at TIMESTAMPTZ;

-- The sponsor notice outbox: one row per (token, channel) for each WARDYN_APPROVAL_NOTIFY channel that sets
-- service_token_expiring, written on the transaction that stamps the token warned, so a crash cannot leave a warned
-- token whose sponsor was never told. A worker on every replica claims due rows under a lease and delivers each at
-- least once, as for approval_notifications (0118), which this table copies but never joins. A row stores the
-- channel's id, never its URL or a rendered body, and never the token: identity, sponsor and expires_at are the
-- audit row's facts, and the sponsor's email is read from people at send time. Deleting the token deletes its rows.
-- last_error is a class ("http_status:503", "no_recipient"), never text a server or a URL error wrote.
--
-- ADDITIVE ONLY: a new table. An older server never reads it, so rows written before a rollback are left unsent.
CREATE TABLE IF NOT EXISTS service_token_notifications (
    id              UUID PRIMARY KEY,
    token_id        UUID NOT NULL REFERENCES api_tokens(id) ON DELETE CASCADE,
    identity        TEXT NOT NULL CHECK (identity <> ''),
    sponsor         TEXT NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    channel         TEXT NOT NULL CHECK (channel ~ '^[a-z0-9_-]{1,32}$'),
    state           TEXT NOT NULL DEFAULT 'pending'
                      CHECK (state IN ('pending','sending','sent','cancelled','dead')),
    attempts        SMALLINT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    lease_until     TIMESTAMPTZ,
    last_error      TEXT NOT NULL DEFAULT '',
    last_attempt_at TIMESTAMPTZ,
    sent_at         TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (token_id, channel)
);

CREATE INDEX IF NOT EXISTS service_token_notifications_due_idx
    ON service_token_notifications (next_attempt_at) WHERE state IN ('pending','sending');
CREATE INDEX IF NOT EXISTS service_token_notifications_purge_idx
    ON service_token_notifications (last_attempt_at) WHERE state IN ('sent','cancelled','dead');

-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on api_tokens gets SELECT, INSERT, UPDATE and DELETE on service_token_notifications.
DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'api_tokens'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON service_token_notifications TO %I', r.rolname);
    END LOOP;
END
$mig$;
