-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A run's place in a tree of child runs: parent_run_id is the run that started it, root_run_id the tree's first
-- run, and child_depth how many runs are above it. A run no run started has all three at their defaults (NULL,
-- NULL, 0). The lineage CHECK holds the three together, with a depth of 1 to 3 for a child, so a tree is at most
-- three runs deep below its first run. Existing runs read as roots, and no row is rewritten.
-- The foreign key and the CHECK are added NOT VALID and validated after (as 0457). The partial indexes list only
-- child runs, so they are empty at creation.
-- run_tree_model_tokens keeps the model tokens every run of a tree has stored, on the tree's first run: a run's
-- usage insert adds to it in the same statement, and it is deleted with that run. exhausted is set once any call of
-- the tree ended its token budget (an answer that could not be counted, or only in part).
-- Re-runnable. The app role gets the new table's grant below, found from the catalog.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS parent_run_id UUID;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS root_run_id UUID;
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS child_depth SMALLINT NOT NULL DEFAULT 0;
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint WHERE conrelid = 'agent_runs'::regclass AND conname = 'agent_runs_parent_run_fk') THEN
    ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_parent_run_fk FOREIGN KEY (parent_run_id) REFERENCES agent_runs(id) NOT VALID;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint WHERE conrelid = 'agent_runs'::regclass AND conname = 'agent_runs_child_lineage_check') THEN
    ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_child_lineage_check CHECK (
      (parent_run_id IS NULL AND root_run_id IS NULL AND child_depth = 0) OR
      (parent_run_id IS NOT NULL AND root_run_id IS NOT NULL AND child_depth BETWEEN 1 AND 3)) NOT VALID;
  END IF;
END $$;
ALTER TABLE agent_runs VALIDATE CONSTRAINT agent_runs_parent_run_fk;
ALTER TABLE agent_runs VALIDATE CONSTRAINT agent_runs_child_lineage_check;
CREATE INDEX IF NOT EXISTS agent_runs_parent_run_id_idx ON agent_runs (parent_run_id) WHERE parent_run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS agent_runs_root_run_id_idx ON agent_runs (root_run_id) WHERE root_run_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS run_tree_model_tokens (
    root_run_id UUID PRIMARY KEY REFERENCES agent_runs(id) ON DELETE CASCADE,
    tokens      BIGINT NOT NULL DEFAULT 0 CHECK (tokens >= 0),
    exhausted   BOOLEAN NOT NULL DEFAULT false
);

-- The app role is granted the new table here, found from the catalog and never by name: every role that may
-- update agent_runs, bar its owner, gets the table.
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON run_tree_model_tokens TO %I', r.rolname);
    END LOOP;
END
$mig$;
