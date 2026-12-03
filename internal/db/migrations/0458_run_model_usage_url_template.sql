-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The url.template of a brokered model call whose answer no meter parser reads (reason unknown_shape): only the
-- brokered route's prefix, known model-API route words and version tokens, every other segment {id}, and no
-- query, so no id, key or free text from a path is kept. '' on every other row and on every row before this
-- migration.
--
-- Adds one column with a constant default, so no row is rewritten. Re-runnable. Split-role installs grant the
-- app role no extra privilege here: a new column on a table it already writes.
ALTER TABLE run_model_usage ADD COLUMN IF NOT EXISTS url_template TEXT NOT NULL DEFAULT '';
