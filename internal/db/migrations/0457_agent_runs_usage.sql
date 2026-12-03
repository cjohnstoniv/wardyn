-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run's resource use (0.11.0-rc.11), measured from outside its sandbox: cumulative CPU seconds and the peak
-- working set of all its containers or pods, where the reading came from, when it was last taken, the per-instance
-- counters later readings are folded against, whether a reading was taken at teardown, and whether the run is
-- still owed its one metrics observation.
--
-- usage_cpu_seconds, usage_peak_memory_bytes, usage_source, usage_sampled_at, usage_counters and
-- usage_observed_at are nullable and NULL for every existing run. usage_final and usage_unobserved are
-- NOT NULL DEFAULT false and usage_overflow NOT NULL DEFAULT 0: constant defaults, so no row is rewritten, and
-- every existing run reads false and 0 (never owed an observation, never partial). The check is added NOT VALID
-- and validated after. The partial index is empty at creation; an install with a large agent_runs can build it
-- CONCURRENTLY under this name before upgrading, and this statement then does nothing (as 0300 does).
-- Re-runnable. The app role gets SELECT, INSERT, UPDATE on run_usage_aggregates only.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_cpu_seconds DOUBLE PRECISION;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_peak_memory_bytes BIGINT;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_source TEXT;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_sampled_at TIMESTAMPTZ;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_counters JSONB;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_final BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_unobserved BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_observed_at TIMESTAMPTZ;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS usage_overflow BIGINT NOT NULL DEFAULT 0;
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint WHERE conrelid = 'agent_runs'::regclass AND conname = 'agent_runs_usage_check') THEN
    ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_usage_check CHECK (
      (usage_cpu_seconds IS NULL OR (usage_cpu_seconds >= 0 AND usage_cpu_seconds < 'Infinity')) AND
      (usage_peak_memory_bytes IS NULL OR usage_peak_memory_bytes >= 0) AND
      usage_overflow >= 0 AND
      (usage_source IS NULL OR usage_source IN ('cgroup', 'metrics_api', 'runner', 'reserved'))) NOT VALID;
  END IF;
END $$;
ALTER TABLE agent_runs VALIDATE CONSTRAINT agent_runs_usage_check;
CREATE INDEX IF NOT EXISTS agent_runs_usage_unobserved_idx ON agent_runs (id) WHERE usage_unobserved;

-- The fleet's cumulative run-usage histograms and counters, one row per series: each run's single observation is
-- added in the same transaction that clears its usage_unobserved, so a crash can neither lose nor repeat it.
-- metric is cpu, memory, unmeasured or partial; source is '' for the two counters; buckets holds one cumulative
-- count per bucket bound, in the order run_usage.go declares them.
CREATE TABLE IF NOT EXISTS run_usage_aggregates (
    metric            TEXT             NOT NULL CHECK (metric IN ('cpu', 'memory', 'unmeasured', 'partial')),
    confinement_class TEXT             NOT NULL CHECK (confinement_class IN ('CC1', 'CC2', 'CC3', 'unknown')),
    source            TEXT             NOT NULL CHECK (source IN ('', 'cgroup', 'metrics_api', 'runner', 'reserved')),
    count             BIGINT           NOT NULL DEFAULT 0 CHECK (count >= 0),
    sum               DOUBLE PRECISION NOT NULL DEFAULT 0 CHECK (sum >= 0 AND sum < 'Infinity'),
    buckets           BIGINT[]         NOT NULL DEFAULT '{}',
    PRIMARY KEY (metric, confinement_class, source)
);

-- The app role is granted the table here, found from the catalog and never by name, as 0453 does for
-- drive_runner_places: every role but the owner that holds UPDATE on agent_runs gets SELECT, INSERT and UPDATE
-- (an observation upserts a row; nothing deletes one).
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE ON run_usage_aggregates TO %I', r.rolname);
    END LOOP;
END
$mig$;
