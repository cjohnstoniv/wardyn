-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- user_types.incarnation: one value per row, set when the row is made and never changed by an edit. A type
-- deleted and made again at the same id gets a new one, so a token exchange that chose a type can tell, under
-- the type's lock at mint, that the row it chose is still the row there. The default is volatile, so adding
-- the column gives every existing row its own fresh value.
ALTER TABLE user_types ADD COLUMN IF NOT EXISTS incarnation UUID NOT NULL DEFAULT gen_random_uuid();
