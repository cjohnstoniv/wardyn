-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A recovered run token's sealed answer (0.11). agent_runs.token_recovery_seal holds the recover door's last answer,
-- sealed under a key only the asking proxy holds (it sends it in X-Wardyn-Recovery-Key and the server never stores
-- it). A proxy whose answer was lost asks again with the same expired token and key, and the door opens the seal and
-- hands back the same token instead of refusing a retired lineage. NULL for every run before this migration and for
-- a recovery asked without a key. The seal opens only while token_jti is still the recovered token.
--
-- Adds one nullable column, so no row is rewritten. Re-runnable. Split-role installs grant the app role no extra
-- privilege here: a new column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS token_recovery_seal BYTEA;
