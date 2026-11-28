-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- agent_runs_tasks_erased_idx: the runs an erasure marked (tasks_erased_at, 0279). Each scheduled-run sweep tick
-- reads every marked run that still owes part of its erasure (RunsOwingErasure): its text, its kept create
-- answer, or its cancel while it waits. A marked run is rare, so the index stays small; alters no table.
CREATE INDEX IF NOT EXISTS agent_runs_tasks_erased_idx ON agent_runs (tasks_erased_at, id) WHERE tasks_erased_at IS NOT NULL;
