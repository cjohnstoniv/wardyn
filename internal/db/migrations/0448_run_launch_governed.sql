-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- agent_runs.launch_governed records whether the run's launch was governed: true when the creator's run was held to a
-- governance unit's ceiling and its pins, false when it stood outside governance (the admin token, local mode, an admin
-- while admin runs are not governed). NULL is a run created before this file. ADDITIVE ONLY: a nullable column with no
-- default, so no row is rewritten. A downgrade stops reading it.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS launch_governed BOOLEAN;
