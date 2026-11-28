-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Whether the token's email_verified claim was present and true at the person's last sign-in, so a later reader
-- that must re-check a verified-email requirement has the evidence. false for a row from before the column.
ALTER TABLE principal_groups ADD COLUMN IF NOT EXISTS email_verified BOOLEAN NOT NULL DEFAULT false;
