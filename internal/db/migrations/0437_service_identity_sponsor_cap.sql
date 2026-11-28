-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity can opt in to being capped by its sponsor's access. Off for every existing row.
ALTER TABLE service_identities ADD COLUMN IF NOT EXISTS sponsor_cap BOOLEAN NOT NULL DEFAULT false;
