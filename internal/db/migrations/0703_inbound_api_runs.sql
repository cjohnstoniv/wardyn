-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- An inbound trust has a scope: `inbound` is today's exchange, a token that calls a run's inbound ports, and
-- `api_runs` is an exchange that yields a short-lived token of the trust's service identity that creates runs and
-- reads those runs' status and output. api_tokens.kind admits `api_runs` for that token. It belongs to no CLI
-- session, so it pairs with cli_session_id IS NULL as an `api` token does. The enum column keeps exactly one kind
-- list: the closed-enum guards count only that list (see 0199).
-- Each provider token under an api_runs trust is exchanged once. inbound_exchange_replays holds the single-use
-- record: the key is the hex SHA-256 of the provider token's decoded claims, never the token. A row is kept until
-- well after the provider token has expired, then a later exchange deletes it.
-- agent_runs.created_via_trust records the trust whose api_runs token created the run. It has no foreign key, so a
-- deleted trust leaves its runs' record (its tokens are revoked by the delete).
ALTER TABLE inbound_trusts ADD COLUMN IF NOT EXISTS scope TEXT NOT NULL DEFAULT 'inbound';
ALTER TABLE inbound_trusts DROP CONSTRAINT IF EXISTS inbound_trusts_scope_check;
ALTER TABLE inbound_trusts ADD CONSTRAINT inbound_trusts_scope_check CHECK (scope IN ('inbound', 'api_runs'));

ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('api', 'cli_access', 'cli_admin', 'inbound', 'assistant', 'api_runs'));
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_cli_session_kind;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_cli_session_kind CHECK ((kind = 'api' OR kind = 'inbound' OR kind = 'assistant' OR kind = 'api_runs') = (cli_session_id IS NULL));

CREATE TABLE IF NOT EXISTS inbound_exchange_replays (
    subject_sha256 TEXT PRIMARY KEY,
    expires_at     TIMESTAMPTZ NOT NULL
);
ALTER TABLE inbound_exchange_replays DROP CONSTRAINT IF EXISTS inbound_exchange_replays_sha_check;
ALTER TABLE inbound_exchange_replays ADD CONSTRAINT inbound_exchange_replays_sha_check CHECK (subject_sha256 ~ '^[0-9a-f]{64}$');
CREATE INDEX IF NOT EXISTS inbound_exchange_replays_expires ON inbound_exchange_replays (expires_at);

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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON inbound_exchange_replays TO %I', r.rolname);
    END LOOP;
END
$mig$;

ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS created_via_trust UUID;
