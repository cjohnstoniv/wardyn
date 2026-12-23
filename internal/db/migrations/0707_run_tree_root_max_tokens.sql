-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The token budget of a tree's first run, kept on the tree's ledger row (0704's run_tree_model_tokens) when a child
-- run is first started under it. A first run's stored proxy config is dropped when it ends, and with it the only
-- record of that budget; the tree's budget hold reads this column instead, so the children still live under an
-- ended first run are held once the tree's tokens are used. NULL is no budget kept: a tree whose children started
-- before this column, or whose first run has no token budget, holds nothing, as before.
--
-- Adds one nullable column, so no row is rewritten and nothing is backfilled. Re-runnable. Split-role installs grant
-- the app role no extra privilege here: a new column on a table it already writes (0704).
ALTER TABLE run_tree_model_tokens ADD COLUMN IF NOT EXISTS root_max_tokens BIGINT CHECK (root_max_tokens IS NULL OR root_max_tokens > 0);
