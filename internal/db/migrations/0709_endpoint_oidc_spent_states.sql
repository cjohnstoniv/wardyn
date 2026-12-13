-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A model-provider endpoint sign-in callback carries a signed state that is good until the attempt expires, and each
-- state is used once on every replica. endpoint_oidc_spent_states holds the single-use record: the key is the hex
-- SHA-256 of the state, never the state. expires_at is when the attempt that carries the state expires; a row is
-- kept until well after that, then a later callback deletes it.
CREATE TABLE IF NOT EXISTS endpoint_oidc_spent_states (
    state_sha256 TEXT        PRIMARY KEY,
    expires_at   TIMESTAMPTZ NOT NULL
);
ALTER TABLE endpoint_oidc_spent_states DROP CONSTRAINT IF EXISTS endpoint_oidc_spent_states_sha_check;
ALTER TABLE endpoint_oidc_spent_states ADD CONSTRAINT endpoint_oidc_spent_states_sha_check CHECK (state_sha256 ~ '^[0-9a-f]{64}$');
CREATE INDEX IF NOT EXISTS endpoint_oidc_spent_states_expires ON endpoint_oidc_spent_states (expires_at);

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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON endpoint_oidc_spent_states TO %I', r.rolname);
    END LOOP;
END
$mig$;
