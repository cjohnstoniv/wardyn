// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const driveReclaimUnknownHoldersMigration = "0433"

// TestMigration_DriveReclaimUnknownHolders_PG applies the snapshot over a database with runs already in it: every run
// that has not ended is listed by id whatever its created_at (one is dated in the future, as a clock moved backwards
// leaves it), an ended run is not, a run inserted after the migration is not, and the row goes with its run. The app
// role, found as a role holding UPDATE on user_drives, may read the table and nothing else; a role holding nothing on
// user_drives gets nothing. migrateBefore stops at the first file at or after "0434", so 0433 is the last one applied.
//
// It runs twice over a split-role install's grants, and the app role ends with SELECT alone both times: once with the
// documented ALTER DEFAULT PRIVILEGES for INSERT, UPDATE and DELETE on future tables set BEFORE the migration (the
// table is created with those grants), and once with the table already there under the documented blanket GRANT on
// every table, and a grant to PUBLIC, when the migration runs.
func TestMigration_DriveReclaimUnknownHolders_PG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, pool *pgxpool.Pool, schema, app string)
	}{
		{"default privileges set before the migration", func(t *testing.T, pool *pgxpool.Pool, schema, app string) {
			pgExec(t, pool, fmt.Sprintf(`ALTER DEFAULT PRIVILEGES IN SCHEMA %s GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`, schema, app))
		}},
		{"blanket grant on the table before the migration", func(t *testing.T, pool *pgxpool.Pool, schema, app string) {
			pgExec(t, pool, `CREATE TABLE drive_reclaim_unknown_holders (
				run_id UUID PRIMARY KEY REFERENCES agent_runs (id) ON DELETE CASCADE, snapshot_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
			pgExec(t, pool, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s`, schema, app))
			pgExec(t, pool, `GRANT ALL ON drive_reclaim_unknown_holders TO PUBLIC`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkDriveReclaimUnknownHolders(t, tc.setup) })
	}
}

func checkDriveReclaimUnknownHolders(t *testing.T, setup func(t *testing.T, pool *pgxpool.Pool, schema, app string)) {
	pool, schema := partialSchemaPool(t, "0428")
	app, _ := auditRole(t, pgPool(t), "wardyn_dru_app")
	other, _ := auditRole(t, pgPool(t), "wardyn_dru_other")
	for _, role := range []string{app, other} {
		pgExec(t, pool, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, role))
	}
	pgExec(t, pool, `GRANT SELECT, INSERT, UPDATE, DELETE ON user_drives TO `+app)
	setup(t, pool, schema, app)

	seq := 0
	seed := func(state, age string) uuid.UUID {
		t.Helper()
		seq++
		id := uuid.New()
		pgExec(t, pool, `INSERT INTO agent_runs (id, created_at, created_by, agent, repo, confinement_class, state, spiffe_id, runner_target, sandbox_ref)
			VALUES ($1, now() - $4::interval, 'sub-a', 'claude-code', 'repo', 'CC1', $2, $3, 'docker', '')`,
			id, state, fmt.Sprintf("spiffe://run/dru-%d", seq), age)
		return id
	}
	running := seed("RUNNING", "-1 day") // created in the future of the migration: a clock that went backwards
	starting := seed("STARTING", "2 hours")
	queued := seed("QUEUED", "1 hour")
	ended := seed("FAILED", "1 hour")

	migrateBefore(t, pool, "0434")

	listed := func(id uuid.UUID) bool {
		return pgScalar[bool](t, pool, `SELECT EXISTS (SELECT 1 FROM drive_reclaim_unknown_holders WHERE run_id = $1)`, id)
	}
	for name, id := range map[string]uuid.UUID{"running": running, "starting": starting, "queued": queued} {
		if !listed(id) {
			t.Errorf("a %s run at the upgrade is not listed", name)
		}
	}
	if listed(ended) {
		t.Error("a run that had ended at the upgrade is listed")
	}
	if later := seed("RUNNING", "0 seconds"); listed(later) {
		t.Error("a run created after the migration is listed")
	}
	pgExec(t, pool, `DELETE FROM agent_runs WHERE id = $1`, running)
	if listed(running) {
		t.Error("a listed run's row outlived its run")
	}

	for priv, wantApp := range map[string]bool{"SELECT": true, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false} {
		if got := pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'drive_reclaim_unknown_holders', $2)`, app, priv); got != wantApp {
			t.Errorf("app role %s on drive_reclaim_unknown_holders = %v, want %v", priv, got, wantApp)
		}
		if pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'drive_reclaim_unknown_holders', $2)`, other, priv) {
			t.Errorf("a role with nothing on user_drives holds %s on drive_reclaim_unknown_holders", priv)
		}
	}
}
