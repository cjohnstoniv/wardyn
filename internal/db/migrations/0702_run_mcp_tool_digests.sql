-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- run_mcp_tool_digests: one row per tool of one MCP server of a run, the first descriptor digest the
-- run's proxy saw for that tool ("sha256:" and 64 hex digits of the tool's list entry). The proxy asks
-- for it again on every later list of the run, and the answer is always this first digest, so a server
-- that changes a tool's description or schema after the run first saw it is told apart from one that
-- did not. The tool's name is kept only as its SHA-256: a tool name is server text, and a name could
-- echo a credential. The store keeps at most 512 rows for each run and server, and at most 4096 rows
-- for each run across all its servers; a run's rows go with it. A row is written once and never changed.
--
-- The app role is granted the table here, found from the catalog and never by name: every role but the
-- owner that holds UPDATE on agent_runs, which the application writes, gets SELECT, INSERT, UPDATE and
-- DELETE on run_mcp_tool_digests.
CREATE TABLE IF NOT EXISTS run_mcp_tool_digests (
    run_id       UUID        NOT NULL REFERENCES agent_runs (id) ON DELETE CASCADE,
    server_key   TEXT        NOT NULL,
    name_sha256  TEXT        NOT NULL,
    first_digest TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, server_key, name_sha256)
);

-- The checks are named and dropped first, so a re-run of this file is idempotent; migrateOn never
-- applies a file it has recorded, so a re-run happens only where this file is not recorded.
ALTER TABLE run_mcp_tool_digests DROP CONSTRAINT IF EXISTS run_mcp_tool_digests_server_key_set;
ALTER TABLE run_mcp_tool_digests DROP CONSTRAINT IF EXISTS run_mcp_tool_digests_name_sha256_form;
ALTER TABLE run_mcp_tool_digests DROP CONSTRAINT IF EXISTS run_mcp_tool_digests_first_digest_form;

ALTER TABLE run_mcp_tool_digests
    ADD CONSTRAINT run_mcp_tool_digests_server_key_set CHECK (server_key <> ''),
    ADD CONSTRAINT run_mcp_tool_digests_name_sha256_form CHECK (name_sha256 ~ '^[0-9a-f]{64}$'),
    ADD CONSTRAINT run_mcp_tool_digests_first_digest_form CHECK (first_digest ~ '^sha256:[0-9a-f]{64}$');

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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_mcp_tool_digests TO %I', r.rolname);
    END LOOP;
END
$mig$;
