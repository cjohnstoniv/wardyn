// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"fmt"
	"slices"
	"testing"
)

const servicePrewrappedMigration = "0461"

// TestMigration0461_GrantsTheAppRole: on a split-role install the migration gives service_image_check_work exactly
// SELECT, INSERT, UPDATE and DELETE for every role other than the table's owner that holds UPDATE on base_images,
// read from the catalog. A role without UPDATE on base_images, and PUBLIC, get none. A re-run grants the same
// verbs. The migration alters base_images, so the owner case is the migrating role itself: it owns the new table
// too, and the catalog read excludes it.
func TestMigration0461_GrantsTheAppRole(t *testing.T) {
	pool, schema := partialSchemaPool(t, servicePrewrappedMigration)
	app, _ := auditRole(t, pgPool(t), "wardyn_pg_app")
	other, _ := auditRole(t, pgPool(t), "wardyn_pg_other")
	for _, role := range []string{app, other} {
		pgExec(t, pool, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, role))
	}
	pgExec(t, pool, `GRANT SELECT, INSERT, UPDATE, DELETE ON base_images TO `+app)
	pgExec(t, pool, `GRANT SELECT, INSERT, DELETE ON base_images TO `+other)

	migrateBefore(t, pool, "0462")

	verbs := []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"}
	want := []string{"SELECT", "INSERT", "UPDATE", "DELETE"}
	check := func(when string) {
		t.Helper()
		for _, verb := range verbs {
			if got := pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'service_image_check_work', $2)`, app, verb); got != slices.Contains(want, verb) {
				t.Errorf("%s: app role %s on service_image_check_work = %v, want %v", when, verb, got, slices.Contains(want, verb))
			}
			for name, role := range map[string]string{"a role without UPDATE on base_images": other, "PUBLIC": "public"} {
				if pgScalar[bool](t, pool, `SELECT has_table_privilege($1, 'service_image_check_work', $2)`, role, verb) {
					t.Errorf("%s: %s holds %s on service_image_check_work", when, name, verb)
				}
			}
		}
	}
	check("after the migration")

	pgExec(t, pool, readMigration(t, servicePrewrappedMigration+"_service_prewrapped_prefix.sql"))
	check("after a re-run")
}
