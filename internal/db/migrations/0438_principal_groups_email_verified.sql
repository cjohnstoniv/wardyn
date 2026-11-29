-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- When a sign-in proved a verified email: the signed_in_at of that very sign-in, so a later reader that must
-- re-check a verified-email requirement trusts the evidence only while it equals the row's signed_in_at. A write
-- that moves signed_in_at without setting it (an older replica's upsert) lapses the evidence. NULL for a row
-- from before the column.
ALTER TABLE principal_groups ADD COLUMN IF NOT EXISTS email_verified_at TIMESTAMPTZ;

-- Two sign-ins in separate transactions can carry equal timestamps, so equality with signed_in_at alone cannot
-- tell an older replica's later write from the sign-in that proved the email. An UPDATE that does not write
-- a different email_verified_at than the row already has has not proved anything itself, so the evidence is
-- cleared: the older replica's upsert, the portal exchange and a plain PutPrincipalGroups all fall here. A
-- verified sign-in writes now(), which differs from the stored value except in the rare case of an equal
-- timestamp; there it is cleared too, which fails closed and costs the sponsor one more sign-in.
CREATE OR REPLACE FUNCTION principal_groups_clear_stale_email_proof() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.email_verified_at IS NOT DISTINCT FROM OLD.email_verified_at THEN
        NEW.email_verified_at := NULL;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS principal_groups_clear_stale_email_proof ON principal_groups;
CREATE TRIGGER principal_groups_clear_stale_email_proof
    BEFORE UPDATE ON principal_groups
    FOR EACH ROW EXECUTE FUNCTION principal_groups_clear_stale_email_proof();
