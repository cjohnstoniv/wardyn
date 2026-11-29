-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A written reason for each wildcard or shared-host allowlist entry of a unit or the boundary, keyed by the entry
-- as stored in allowed_domains. Additive only: a column on an existing table, so it needs no grants.
ALTER TABLE governance_units ADD COLUMN IF NOT EXISTS domain_reasons JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE governance_boundary ADD COLUMN IF NOT EXISTS domain_reasons JSONB NOT NULL DEFAULT '{}'::jsonb;
