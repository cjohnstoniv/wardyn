-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Where a run's terminal output is kept (0.11): '' is stream, the output copied to the agent's container log as it
-- runs; 'recording-only' keeps it out of every container log, and the run's output is read from its recording alone.
-- Resolved once at dispatch from the run's policy and its ceiling, and read on every later read of the run's output.
--
-- Additive only: a replica of an earlier release neither writes nor reads the column, and its default is stream.
-- Split-role installs grant the app role no extra privilege here: this is a column on a table it already writes.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS recording_output TEXT NOT NULL DEFAULT ''
    CHECK (recording_output IN ('', 'recording-only'));
