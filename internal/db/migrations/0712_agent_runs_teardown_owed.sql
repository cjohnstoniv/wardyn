-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run a service identity's suspension, hand-over or retirement is ending carries teardown_owed_at from just before
-- its kill until the kill's teardown is confirmed. The kill makes the run KILLED before it stops the sandbox and
-- revokes the credentials, so a teardown that fails leaves a terminal run: the mark is what lets a repeat of a
-- suspension or retirement find that run again, tear it down again and answer success only once it is done.
--
-- An earlier release left such a run with no mark. The backfill marks a service identity's KILLED run whose teardown
-- the database still shows unfinished: a sandbox never confirmed stopped (sandbox_ref set), a revoke still owed
-- (revoke_owed_at), a proxy config the kill never dropped, or a latest run.kill row whose outcome is failure. A run a
-- repeat then tears down again gets one more run.kill row; a marked run is kept by the run-history retention sweep
-- until a repeat clears it. Every other row stays NULL, nothing owed. The file runs in one transaction, so the
-- ALTER's lock on agent_runs is held through the backfill's read of the killed service runs. Re-runnable. Split-role
-- installs grant the app role no extra privilege: a new column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS teardown_owed_at timestamptz;

UPDATE agent_runs r SET teardown_owed_at = now()
 WHERE r.teardown_owed_at IS NULL AND r.state = 'KILLED' AND r.created_by LIKE 'service:%'
   AND (r.sandbox_ref <> '' OR r.revoke_owed_at IS NOT NULL
        OR EXISTS (SELECT 1 FROM run_proxy_configs p WHERE p.run_id = r.id)
        OR (SELECT e.outcome FROM audit_events e WHERE e.run_id = r.id AND e.action = 'run.kill'
             ORDER BY e.seq DESC LIMIT 1) = 'failure');
