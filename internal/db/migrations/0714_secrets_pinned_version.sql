-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The exact Key Vault version a pointer row's last save wrote, so a read fetches that version and never "the newest": a
-- write attempt that lands late, or whose save was rolled back, is then never served through the row. It is a column
-- of its own because every release parses kek_id as "<store>:<object>#<count>" and refuses anything else (the Key
-- Vault ref parsers read the count as an integer), so the version cannot ride in kek_id. NULL on every existing row,
-- and on every row an older release writes: no backfill, so such a row keeps reading the newest version until its
-- first save under this release.
ALTER TABLE secrets ADD COLUMN IF NOT EXISTS pinned_version TEXT;

-- A pin names the value a row held when it was written. Any later statement that rewrites the value (a local save,
-- a guarded save, an external upsert with the same text, a move between stores, a rewrap or a conversion) and does not
-- set a new pin would leave the old one naming a value the row no longer holds, so the trigger clears it. This is a
-- trigger and not a CHECK constraint, because a CHECK would make an older release's UPDATE fail its save. A change to
-- last_used_at alone keeps the pin. The trigger function touches no table: no grant changes.
CREATE OR REPLACE FUNCTION secrets_clear_stale_pin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.pinned_version := NULL; RETURN NEW; END $$;

DROP TRIGGER IF EXISTS secrets_clear_stale_pin ON secrets;
CREATE TRIGGER secrets_clear_stale_pin BEFORE UPDATE ON secrets FOR EACH ROW
WHEN (OLD.pinned_version IS NOT NULL AND NEW.pinned_version IS NOT DISTINCT FROM OLD.pinned_version
      AND (NEW.value_rev, NEW.enc_version, NEW.kek_id, NEW.ciphertext)
          IS DISTINCT FROM (OLD.value_rev, OLD.enc_version, OLD.kek_id, OLD.ciphertext))
EXECUTE FUNCTION secrets_clear_stale_pin();
