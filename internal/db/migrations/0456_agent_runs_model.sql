-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run's model pick (0.11). agent_runs.model is the model a run picked from its model provider's list for its
-- own agent, written once at create; '' for every run before this migration and for a run that picked none,
-- which uses the harness's model on its provider. A queued start, dispatch, revive and restart read it back.
--
-- Adds one column with a constant default, so no row is rewritten. Re-runnable. Split-role installs grant the
-- app role no extra privilege here: a new column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS model TEXT NOT NULL DEFAULT '';
