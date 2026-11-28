-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- When a sign-in proved a verified email: the signed_in_at of that very sign-in, so a later reader that must
-- re-check a verified-email requirement trusts the evidence only while it equals the row's signed_in_at. A write
-- that moves signed_in_at without setting it (an older replica's upsert) lapses the evidence. NULL for a row
-- from before the column.
ALTER TABLE principal_groups ADD COLUMN IF NOT EXISTS email_verified_at TIMESTAMPTZ;
