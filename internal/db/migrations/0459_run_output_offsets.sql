-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Byte offsets for a run's live output, so a stream reader on any replica resumes at the same byte
-- (GET /runs/{id}/output/stream). run_output_captures.gen is the run's current capture generation: every tail
-- that captures a run's stdout (a dispatch's, a revive's, a recovery's re-read) takes the next one, under the
-- row's lock, so the number orders captures across replicas whatever their clocks. A chunk's capture_gen and
-- start_off name its capture and the offset of its first masked byte within it; run_outputs.total_bytes is the
-- masked bytes a stdout capture held in all, so its stored tail starts at total_bytes - octet_length(output).
-- NULL on rows an older release wrote: the stream serves no offsets from them.
--
-- New columns are nullable with no default: no row is rewritten. Re-runnable.
CREATE TABLE IF NOT EXISTS run_output_captures (
    run_id UUID PRIMARY KEY REFERENCES agent_runs (id) ON DELETE CASCADE,
    gen    BIGINT NOT NULL CHECK (gen > 0)
);
ALTER TABLE run_output_chunks ADD COLUMN IF NOT EXISTS capture_gen BIGINT CHECK (capture_gen > 0);
ALTER TABLE run_output_chunks ADD COLUMN IF NOT EXISTS start_off BIGINT CHECK (start_off >= 0);
ALTER TABLE run_outputs ADD COLUMN IF NOT EXISTS capture_gen BIGINT CHECK (capture_gen > 0);
ALTER TABLE run_outputs ADD COLUMN IF NOT EXISTS total_bytes BIGINT CHECK (total_bytes >= 0);
CREATE INDEX IF NOT EXISTS run_output_chunks_run_gen_idx ON run_output_chunks (run_id, capture_gen, seq);

-- The app role is granted the new table here, found from the catalog and never by name: every role but the
-- owner that holds UPDATE on agent_runs gets SELECT, INSERT and UPDATE on run_output_captures.
DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'agent_runs'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_output_captures TO %I', r.rolname);
    END LOOP;
END
$mig$;
