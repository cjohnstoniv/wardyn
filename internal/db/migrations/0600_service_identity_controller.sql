-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity can be an identity controller: a credential that may only suspend, resume and retire other
-- service identities. controller is set when the identity is created and never changes. Every row before this
-- migration is false.

ALTER TABLE service_identities ADD COLUMN IF NOT EXISTS controller BOOLEAN NOT NULL DEFAULT false;
