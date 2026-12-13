-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A VM run's sign-in resume in flight (0230's desktop_vm_sign_ins): resuming_at is set under the run's operation lock
-- before the guest is asked to continue the agent, and cleared with the pause mark once the continue is recorded. A
-- row that still carries it names a pause whose guest state is unknown: the continue may have landed while the mark
-- stayed. The run page then does not say paused, and a pause sends the guest a stop under a new generation before it
-- answers paused.
--
-- NULL is no resume in flight, which is every existing row. Adds one nullable column, so no row is rewritten and nothing
-- is backfilled. Re-runnable. Split-role installs grant the app role no extra privilege: a new column on a table it
-- already writes.
ALTER TABLE desktop_vm_sign_ins ADD COLUMN IF NOT EXISTS resuming_at timestamptz;
