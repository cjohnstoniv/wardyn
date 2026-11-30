-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- An approval raised by a run's proxy or an MCP server's proxy names the policy it was raised under, so a
-- decision made after that policy changed can be refused instead of applied to bytes the person deciding never saw.
-- This migration adds the stamp (policy_generation and policy_digest for the run's proxy, policy_mcp_server
-- for an MCP server's) and the two functions that judge it. Nothing reads or writes them yet: every
-- existing row keeps generation 0, digest '' and no server, and no trigger or index depends on them.
-- 0455 brings the fence (the trigger that refuses a stale decision) and replaces the pending-row dedup index
-- with one that includes the stamp, in the release where every writer stamps.
-- The functions run with the caller's own rights over tables the caller already reads, so they take no
-- grant. 0123's retention functions are granted to the audit writers alone because they are SECURITY
-- DEFINER and delete; these are not, and revoking PUBLIC execute here would only break the trigger 0455 adds.
ALTER TABLE approvals ADD COLUMN IF NOT EXISTS policy_generation INTEGER NOT NULL DEFAULT 0;
ALTER TABLE approvals ADD COLUMN IF NOT EXISTS policy_digest     TEXT    NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN IF NOT EXISTS policy_mcp_server TEXT    NOT NULL DEFAULT '';

-- The kinds no proxy policy judges. Go's types.PolicyExemptKind is tested against this list.
CREATE OR REPLACE FUNCTION approval_policy_exempt(p_kind TEXT) RETURNS BOOLEAN LANGUAGE sql IMMUTABLE AS $fn$
  SELECT p_kind IN ('credential_reauth', 'human_takeover', 'file_download')
$fn$;

-- The one rule: an approval is current while the policy it names is the one in force.
CREATE OR REPLACE FUNCTION approval_policy_current(p_run UUID, p_kind TEXT, p_gen INTEGER, p_digest TEXT, p_mcp TEXT)
RETURNS BOOLEAN LANGUAGE sql STABLE AS $fn$
  SELECT CASE
    WHEN approval_policy_exempt(p_kind) THEN true
    WHEN p_mcp <> '' THEN p_digest <> '' AND COALESCE((SELECT bool_and(m.policy_digest = p_digest)
           FROM run_mcp_sandboxes m WHERE m.run_id = p_run AND m.server_key = p_mcp), false)
    ELSE p_gen >= 1 AND COALESCE((SELECT COALESCE((SELECT (e.elem->>'generation')::int
             FROM jsonb_array_elements(r.policy_generations) WITH ORDINALITY AS e(elem, ord)
            WHERE COALESCE((e.elem->>'abandoned')::boolean, false) = false
            ORDER BY e.ord DESC LIMIT 1), 1) = p_gen
           FROM agent_runs r WHERE r.id = p_run), false)
  END
$fn$;
