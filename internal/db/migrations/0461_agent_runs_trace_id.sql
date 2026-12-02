-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A traced run's W3C trace id (0.11). agent_runs.trace_id is 32 lowercase hex digits that wardynd mints once at
-- create while the site's run_tracing feature is on; '' for every run before this migration and for every untraced
-- run. The audit sinks stamp it on the run's rows on their way out, the run proxy names it in the traceparent it
-- sends, and dispatch gives it to the sandbox as TRACEPARENT. It is random, never caller text.
--
-- Adds one column with a constant default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: a new column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS trace_id TEXT NOT NULL DEFAULT '';
