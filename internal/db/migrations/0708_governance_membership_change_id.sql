-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The governance change that wrote a membership, kept on an elevation's row when its approval writes it. The
-- expiry event of an elevation names the approval and ticket that granted that row, read from this column.
-- NULL is no change recorded: every other membership, and an elevation that predates the column, whose expiry
-- event finds its approval by the person and unit.
--
-- Adds one nullable column, so no row is rewritten and nothing is backfilled. Re-runnable. Split-role installs
-- grant the app role no extra privilege here: a new column on a table it already writes (0207).
ALTER TABLE governance_memberships ADD COLUMN IF NOT EXISTS change_id UUID;
