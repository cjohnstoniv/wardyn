-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The client and environment a run's launcher declared at create (POST /runs client and environment), written once at
-- insert, copied to a child run from its parent, and blanked by a person's erasure of their run text. Each is '' or 1
-- to 63 letters, digits, '-', '_' or '.', starting and ending with a letter or digit; wardynd checks the form, the table
-- does not. The audit sinks stamp both on the run's rows on their way out, and the run's gateway tokens carry them.
--
-- Adds two columns with a constant default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: new columns on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS client TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS environment TEXT NOT NULL DEFAULT '';
