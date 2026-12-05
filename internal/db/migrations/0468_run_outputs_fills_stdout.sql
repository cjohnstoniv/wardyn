-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Whether a run's recording row stands in for its direct stdout (0.11). run_outputs.fills_stdout is true on a row
-- read from the run's recording that replaced the run's direct stdout capture stored incomplete (a fill), or that
-- replaced such a row. A complete direct capture that lands later, such as the one a replica that took the run over
-- writes, replaces only such a row. A recording row that replaced no direct capture (none yet, a pending row, a
-- capture gap) is false, and a later stdout capture never replaces it. False for every row before this migration:
-- a row whose origin is not known is kept as a recording that filled nothing.
--
-- Adds one column with a constant default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: a new column on a table it already writes.
ALTER TABLE run_outputs ADD COLUMN IF NOT EXISTS fills_stdout BOOLEAN NOT NULL DEFAULT false;
