-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- 0454 added the policy stamp an approval is raised under and the function that judges it, and nothing read
-- them. From this release every writer of a bound approval stamps it, so the fence lands here, with them.
-- The trigger refuses a decision (PENDING to APPROVED or DENIED) on an approval whose stamp is not the policy
-- in force, with SQLSTATE WA001, after taking the subject's lock (the run row for the run's proxy, the
-- server's sandbox rows for an MCP server) so a decision and a policy change serialise in both orders. It
-- covers every writer, an older binary's UPDATE included. PENDING to EXPIRED or CANCELLED, a takeover's
-- holder change and a rejoin stamp do not fire it. Exempt kinds always pass.
-- The pending-row dedup index now keys on the whole stamp, so the PENDING rows of an outgoing and an incoming
-- proxy, of two MCP servers, or of an MCP server and the agent never collide on equal scope bytes. As in 0213,
-- the new index is built before the old one is dropped, so uniqueness holds throughout; the new key is
-- wider than the old one, so the existing rows already satisfy it.
-- No backfill: an existing PENDING row keeps generation 0 and no digest, which is never current, so it closes
-- on its next decide, poll or rejoin. The function runs with the caller's own rights, as 0454's do.

-- The fence every writer passes: no PENDING row moves to APPROVED or DENIED unless it is current. It takes the
-- subject's lock first (§2.4): the run row for the run's proxy, the server's sandbox rows for an MCP server.
CREATE OR REPLACE FUNCTION approvals_policy_fence() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
  IF approval_policy_exempt(OLD.kind) THEN
    RETURN NEW;
  END IF;
  IF OLD.policy_mcp_server = '' THEN
    PERFORM 1 FROM agent_runs WHERE id = OLD.run_id FOR SHARE;
  ELSE
    PERFORM 1 FROM run_mcp_sandboxes WHERE run_id = OLD.run_id AND server_key = OLD.policy_mcp_server FOR SHARE;
  END IF;
  IF NOT approval_policy_current(OLD.run_id, OLD.kind, OLD.policy_generation, OLD.policy_digest, OLD.policy_mcp_server) THEN
    RAISE EXCEPTION 'approval_policy_changed: approval % was raised under an earlier policy', OLD.id USING ERRCODE = 'WA001';
  END IF;
  RETURN NEW;
END
$fn$;

DROP TRIGGER IF EXISTS approvals_policy_fence ON approvals;
CREATE TRIGGER approvals_policy_fence BEFORE UPDATE OF state ON approvals FOR EACH ROW
  WHEN (OLD.state = 'PENDING' AND NEW.state IN ('APPROVED', 'DENIED'))
  EXECUTE FUNCTION approvals_policy_fence();

CREATE UNIQUE INDEX IF NOT EXISTS approvals_pending_noncred_stamp_hash_uniq
  ON approvals (run_id, kind, policy_generation, policy_digest, policy_mcp_server, sha256(jsonb_send(requested_scope)))
  WHERE state = 'PENDING' AND kind <> 'credential';
DROP INDEX IF EXISTS approvals_pending_noncred_hash_uniq;
