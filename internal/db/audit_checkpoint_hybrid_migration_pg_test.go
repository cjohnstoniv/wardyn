// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"context"
	"strings"
	"testing"
)

const auditCheckpointHybridMigration = "0465"

// TestMigration0465_UpgradeKeepsCheckpoint2Rows applies 0465 over a schema holding checkpoint/2 rows, as an
// upgrade from rc.12 does: the rows keep every byte and get both hybrid columns NULL; the 64-byte signature
// CHECK, the append-only triggers and the table's grants are what they were; the new CHECK takes both columns
// or neither, the hybrid set only, and a 4627-byte ML-DSA signature only; an insert naming only the columns an
// earlier release names still works; UPDATE and DELETE stay refused; and a re-run changes nothing.
func TestMigration0465_UpgradeKeepsCheckpoint2Rows(t *testing.T) {
	ctx := context.Background()
	pool, _ := partialSchemaPool(t, auditCheckpointHybridMigration)
	pgExec(t, pool, checkpointInsertSQL, 1, 10)
	pgExec(t, pool, checkpointInsertSQL, 11, 20)
	rowsBefore := pgScalar[string](t, pool, `SELECT string_agg(seq_lo || ':' || kid || ':' || statement || ':' || encode(signature, 'hex'), ',' ORDER BY seq_lo) FROM audit_checkpoints`)
	aclBefore := pgScalar[string](t, pool, `SELECT COALESCE(relacl::text, '') FROM pg_class WHERE oid = 'audit_checkpoints'::regclass`)
	trigSQL := `SELECT string_agg(tgname || ':' || tgenabled::text || ':' || pg_get_triggerdef(oid), ',' ORDER BY tgname) FROM pg_trigger WHERE tgrelid = 'audit_checkpoints'::regclass AND NOT tgisinternal`
	trigBefore := pgScalar[string](t, pool, trigSQL)

	migrateBefore(t, pool, "0466")

	if got := pgScalar[string](t, pool, `SELECT string_agg(seq_lo || ':' || kid || ':' || statement || ':' || encode(signature, 'hex'), ',' ORDER BY seq_lo) FROM audit_checkpoints`); got != rowsBefore {
		t.Fatalf("the checkpoint/2 rows changed:\n before %s\n after  %s", rowsBefore, got)
	}
	if n := pgScalar[int](t, pool, `SELECT count(*)::int FROM audit_checkpoints WHERE alg_set IS NULL AND signature_mldsa IS NULL`); n != 2 {
		t.Fatalf("%d checkpoint/2 rows with both hybrid columns NULL, want 2", n)
	}
	if got := pgScalar[string](t, pool, `SELECT COALESCE(relacl::text, '') FROM pg_class WHERE oid = 'audit_checkpoints'::regclass`); got != aclBefore {
		t.Errorf("the table's grants changed: %q -> %q", aclBefore, got)
	}
	if got := pgScalar[string](t, pool, trigSQL); got != trigBefore {
		t.Errorf("the triggers changed:\n before %s\n after  %s", trigBefore, got)
	}

	hybridInsert := `INSERT INTO audit_checkpoints (seq_lo, seq_hi, kid, statement, signature, alg_set, signature_mldsa)
		VALUES ($1, $2, 'h', '{}', decode(repeat('00', 64), 'hex'), $3, decode(repeat('00', $4), 'hex'))`
	for name, args := range map[string][]any{
		"alg_set without a signature": {21, 30, "ed25519+ml-dsa-87", 0},
		"another algorithm set":       {21, 30, "ed25519+ml-dsa-65", 4627},
		"a short ML-DSA signature":    {21, 30, "ed25519+ml-dsa-87", 4626},
	} {
		q := hybridInsert
		if args[3] == 0 {
			q = `INSERT INTO audit_checkpoints (seq_lo, seq_hi, kid, statement, signature, alg_set) VALUES ($1, $2, 'h', '{}', decode(repeat('00', 64), 'hex'), $3)`
			args = args[:3]
		}
		if _, err := pool.Exec(ctx, q, args...); err == nil || !strings.Contains(err.Error(), "audit_checkpoints_hybrid_pair") {
			t.Errorf("%s: %v, want the hybrid pair CHECK", name, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_checkpoints (seq_lo, seq_hi, kid, statement, signature, signature_mldsa)
		VALUES (21, 30, 'h', '{}', decode(repeat('00', 64), 'hex'), decode(repeat('00', 4627), 'hex'))`); err == nil {
		t.Error("a signature without alg_set was accepted")
	}
	if _, err := pool.Exec(ctx, hybridInsert, 21, 30, "ed25519+ml-dsa-87", 4627); err != nil {
		t.Fatalf("a checkpoint/3 row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_checkpoints (seq_lo, seq_hi, kid, statement, signature, alg_set, signature_mldsa)
		VALUES (31, 40, 'h', '{}', '\x00', 'ed25519+ml-dsa-87', decode(repeat('00', 4627), 'hex'))`); err == nil {
		t.Error("the 64-byte signature CHECK no longer holds")
	}
	pgExec(t, pool, checkpointInsertSQL, 41, 50) // an earlier release's insert names neither new column

	for name, q := range map[string]string{
		"UPDATE": `UPDATE audit_checkpoints SET alg_set = NULL, signature_mldsa = NULL WHERE seq_lo = 21`,
		"DELETE": `DELETE FROM audit_checkpoints WHERE seq_lo = 1`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s after 0465: %v, want the append-only refusal", name, err)
		}
	}

	pgExec(t, pool, readMigration(t, auditCheckpointHybridMigration+"_audit_checkpoint_hybrid.sql"))
	if n := pgScalar[int](t, pool, `SELECT count(*)::int FROM pg_constraint WHERE conrelid = 'audit_checkpoints'::regclass AND conname = 'audit_checkpoints_hybrid_pair'`); n != 1 {
		t.Fatalf("after a re-run: %d hybrid pair constraints, want 1", n)
	}
	if n := pgScalar[int](t, pool, `SELECT count(*)::int FROM audit_checkpoints`); n != 4 {
		t.Fatalf("after a re-run: %d checkpoints, want 4", n)
	}
	pgExec(t, pool, `INSERT INTO audit_signer_capabilities (replica, alg_set, seen_at) VALUES ('r1', 'none', now())`)
	if _, err := pool.Exec(ctx, `INSERT INTO audit_signer_capabilities (replica, alg_set, seen_at) VALUES ('r2', 'rsa', now())`); err == nil {
		t.Error("audit_signer_capabilities took an unknown algorithm set")
	}
}

// TestMigration0465_GrantsCapabilitiesToTheAppendRoles: on a split-role install the roles that may call
// audit_append (found from the catalog) get SELECT, INSERT, UPDATE and DELETE on audit_signer_capabilities, and
// keep exactly INSERT and SELECT on audit_checkpoints; a role with only CONNECT gets nothing.
func TestMigration0465_GrantsCapabilitiesToTheAppendRoles(t *testing.T) {
	f := newUpgradeFixture(t, 3)
	f.convert(t)
	for verb, want := range map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "TRUNCATE": false} {
		if got := pgScalar[bool](t, f.owner, `SELECT has_table_privilege($1, 'audit_signer_capabilities', $2)`, f.appRole, verb); got != want {
			t.Errorf("app role %s on audit_signer_capabilities = %v, want %v", verb, got, want)
		}
	}
	for verb, want := range map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false} {
		if got := pgScalar[bool](t, f.owner, `SELECT has_table_privilege($1, 'audit_checkpoints', $2)`, f.appRole, verb); got != want {
			t.Errorf("app role %s on audit_checkpoints = %v, want %v", verb, got, want)
		}
	}
	nobody, _ := auditRole(t, pgPool(t), "wardyn_cap_nobody")
	if pgScalar[bool](t, f.owner, `SELECT has_table_privilege($1, 'audit_signer_capabilities', 'SELECT')`, nobody) {
		t.Error("a role with nothing but CONNECT can read audit_signer_capabilities")
	}
}
