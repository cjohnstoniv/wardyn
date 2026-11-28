// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// splitRoleRecipeStep3c is the step of the operations guide's split-role conversion that takes the app role's writes
// back from the tables a migration made read-only for it, read from the guide so the test runs what operators run, with
// the guide's role name swapped for the test's.
func splitRoleRecipeStep3c(t *testing.T, role string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootFromDB(t), "docs", "OPERATIONS.md"))
	if err != nil {
		t.Fatalf("read operations guide: %v", err)
	}
	doc := string(raw)
	from := strings.Index(doc, "-- 3c. ")
	to := strings.Index(doc, "-- 4. Every FUTURE migration")
	if from < 0 || to < from {
		t.Fatal("the operations guide's split-role recipe has no step 3c before step 4")
	}
	return strings.ReplaceAll(doc[from:to], "wardyn_app", role)
}

// runSplitRoleRecipe runs steps 2 and 3c of the guide's recipe as an operator would after the schema was migrated: the
// blanket GRANT on every table, then the version-aware exception.
func runSplitRoleRecipe(t *testing.T, pool *pgxpool.Pool, schema, app string) {
	t.Helper()
	pgExec(t, pool, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s`, schema, app))
	pgExec(t, pool, splitRoleRecipeStep3c(t, app))
}

// wantJournal fails unless the journal's row for the migration is as the subtest expects: the stop value of
// partialSchemaPool is exclusive, so a fixture can stop one migration short of the one it names.
func wantJournal(t *testing.T, pool *pgxpool.Pool, filename string, want bool) {
	t.Helper()
	if got := pgScalar[bool](t, pool, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE filename = $1)`, filename); got != want {
		t.Fatalf("journal row for %s present = %v, want %v", filename, got, want)
	}
}

func wantSelectOnly(t *testing.T, pool *pgxpool.Pool, role, table string) {
	t.Helper()
	for priv, want := range map[string]bool{"SELECT": true, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false} {
		if got := pgScalar[bool](t, pool, `SELECT has_table_privilege($1, $2::text, $3)`, role, table, priv); got != want {
			t.Errorf("app role %s on %s = %v, want %v", priv, table, got, want)
		}
	}
}

// TestSplitRoleRecipe_KeepsReadOnlyTables_PG converts to a split role AFTER the migrations ran, the order the migrations
// cannot guard: the blanket GRANT on every table would give the app role writes back on the Windows licence leases
// (0427) and the unknown-holder list of drive reclaims (0433), so a lease of a live run, or a row that holds a reclaim
// off, could be deleted. Step 3c of the guide's recipe takes them back, only for a migration the database has applied.
func TestSplitRoleRecipe_KeepsReadOnlyTables_PG(t *testing.T) {
	t.Run("after 0433, the unknown-holder list", func(t *testing.T) {
		pool, schema := partialSchemaPool(t, "0428")
		app, _ := auditRole(t, pgPool(t), "wardyn_srr_app")
		pgExec(t, pool, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, app))
		migrateBefore(t, pool, "0434")
		wantJournal(t, pool, "0427_windows_licences.sql", true)
		wantJournal(t, pool, "0433_drive_reclaim_unknown_holders.sql", true)
		runSplitRoleRecipe(t, pool, schema, app)
		wantSelectOnly(t, pool, app, "drive_reclaim_unknown_holders")
		wantSelectOnly(t, pool, app, "windows_licence_leases")
		if !pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'user_drives', 'DELETE')`, app) {
			t.Error("the recipe took writes away from a table it must leave alone")
		}
	})
	t.Run("past 0427, first-time separation of a migrated schema", func(t *testing.T) {
		pool, schema := partialSchemaPool(t, "0428") // exclusive: applies through 0427, not 0428
		app, _ := auditRole(t, pgPool(t), "wardyn_srr_lease")
		pgExec(t, pool, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, app))
		wantJournal(t, pool, "0427_windows_licences.sql", true)
		wantJournal(t, pool, "0433_drive_reclaim_unknown_holders.sql", false)
		runSplitRoleRecipe(t, pool, schema, app)
		wantSelectOnly(t, pool, app, "windows_licence_leases")
	})
	t.Run("before 0427, the tables are not there and the step is skipped", func(t *testing.T) {
		pool, schema := partialSchemaPool(t, "0427") // exclusive: applies through 0426, not 0427
		app, _ := auditRole(t, pgPool(t), "wardyn_srr_old")
		pgExec(t, pool, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, app))
		wantJournal(t, pool, "0427_windows_licences.sql", false)
		runSplitRoleRecipe(t, pool, schema, app)
		if !pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'user_drives', 'DELETE')`, app) {
			t.Error("the blanket grant did not reach user_drives")
		}
	})
}
