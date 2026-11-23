-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Walls for runs placed on a registered runner (#3860): one narrow-only document per runner. Additive only.
CREATE TABLE IF NOT EXISTS runner_walls (
    runner_id  UUID PRIMARY KEY REFERENCES runners(id) ON DELETE CASCADE,
    spec       JSONB NOT NULL,
    version    BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by TEXT NOT NULL
);
