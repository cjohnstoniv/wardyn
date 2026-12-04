-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run's agent exit code (0.11). agent_runs.exit_code is the code the agent process was seen to exit with, written
-- once by whichever end of the run won its terminal transition (the completion watcher, the reconciler, or the
-- runner's exit receipt), and reset when a kept run is revived. NULL for a run still going and for every run before
-- this migration, and for a run that ended with no exit of the agent's own seen: a vanished sandbox, a kill, a
-- driver's stand-in code, or the code Wardyn gives an agent whose kernel policy was lost.
--
-- Adds one nullable column with no default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: a new column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS exit_code INTEGER;
