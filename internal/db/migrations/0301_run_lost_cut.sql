-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- agent_runs.lost_gen counts a run's lost marks; lost_cut_gen is the generation whose network cut the server has
-- not yet seen confirmed (NULL: none pending). The lost mark sets both in its own write, and only a confirmed
-- stop of that generation clears lost_cut_gen (store.RunLostCutter), so the copy-out door into a kept run stays
-- shut from the mark until its stop is confirmed. A run kept lost when this migration runs starts generation 1
-- with its cut pending, so its door opens only after the lease sweep's next confirmed stop.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS lost_gen bigint NOT NULL DEFAULT 0;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS lost_cut_gen bigint NULL;
UPDATE agent_runs SET lost_gen = 1, lost_cut_gen = 1 WHERE state = 'RUNNING' AND lost_at IS NOT NULL AND lost_gen = 0;
