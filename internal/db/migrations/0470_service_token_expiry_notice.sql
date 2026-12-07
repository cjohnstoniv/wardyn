-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity's API token is warned once before it expires. api_tokens.expiry_warned_at is when the
-- expiry sweep wrote the token's service_identity.token.expiring audit row; the sweep sets it on the transaction
-- that writes the row and never warns a token that has it. NULL for every token not warned, and for every token
-- before this migration.
--
-- Adds one nullable column with no default, so no row is rewritten. Re-runnable. Split-role installs grant the app
-- role no extra privilege here: a new column on a table it already writes. An older server ignores the column.
ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS expiry_warned_at TIMESTAMPTZ;
