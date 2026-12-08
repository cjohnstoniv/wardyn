-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- An advisory valid-until date on a stored secret (0.11). secrets.advisory_valid_until is the date an operator
-- says the credential behind a shared secret stops being good at its issuer: it is shown in the shared-secret list
-- and drives a setup-status warning (within 14 days) and error (once passed). It is advice only: nothing deletes,
-- refuses or stops serving the secret on that date. NULL when none was given, and for every row before this
-- migration. A write of the secret that names no date clears it, so the date always describes the value beside it.
--
-- It is NOT secrets.expires_at, the delete date the daily expiry sweep enforces (0069); the sweep never reads
-- this column.
--
-- Adds one nullable column with no default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: a new column on a table it already writes.
ALTER TABLE secrets ADD COLUMN IF NOT EXISTS advisory_valid_until TIMESTAMPTZ;
