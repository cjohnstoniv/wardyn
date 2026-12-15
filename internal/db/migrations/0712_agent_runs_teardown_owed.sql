-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run a service identity's suspension, hand-over or retirement is ending carries teardown_owed_at from just before
-- its kill until the kill's teardown is confirmed. The kill makes the run KILLED before it stops the sandbox and
-- revokes the credentials, so a teardown that fails leaves a terminal run: the mark is what lets a repeat of the
-- request find that run again, tear it down again and answer success only once it is done.
--
-- NULL is nothing owed, which is every existing row. Adds one nullable column, so no row is rewritten and nothing is
-- backfilled. Re-runnable. Split-role installs grant the app role no extra privilege: a new column on a table it
-- already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS teardown_owed_at timestamptz;
