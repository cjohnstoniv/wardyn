// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// Pin for the other exit through which a migration run that does not reach its
// tail could strip an operator's ENABLE ALWAYS hardening off
// audit_events_chain.
//
// The loop-error arm is covered by
// TestPG_MigrateKeepsAnAlwaysTriggerAcrossAFAILEDMigration. This is the sibling
// exit: a restore deferred onto the caller's context. wardynd gives
// connect-and-migrate a deadline, and migrateOn logs every file's elapsed time
// precisely so a slow one is visible before that deadline turns it fatal — so a
// context that expires between two migrations is a designed-for exit, not an
// exotic one. Handed the dead context, a deferred restore's statements would
// both fail before reaching the wire, it could only log that it could not tell,
// and 0056-0058 would already have committed their DROP TRIGGER + CREATE
// TRIGGER: the hardening gone for good, since the next boot's capture reads the
// reverted 'O' as the shipped state and those files are recorded applied.
//
// The cancellation is driven deterministically rather than by timing: the
// executor below cancels the run at the moment migrateOn asks whether the file
// AFTER the last trigger-defining migration is applied, which is the instant the
// hardening has just been reverted and nothing has yet restored it. When the
// last trigger-defining migration is also the last migration (0112 was, when this was written),
// there is no such file, and the cancel fires on the first statement of the
// post-loop trigger check instead: the same instant.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
)

// cancelAtMigration is a migrationExecutor that cancels the run just before
// migrateOn's applied-check for one named file.
type cancelAtMigration struct {
	migrationExecutor
	at     string // the file to cancel before; "" cancels on the first statement after `last`
	last   string // the last trigger-defining file, used only when at is ""
	cancel context.CancelFunc
	fired  bool
	seen   bool
}

func (c *cancelAtMigration) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	isCheck := strings.Contains(sql, "FROM schema_migrations WHERE filename") && len(args) == 1
	if !c.fired && isCheck {
		if name, ok := args[0].(string); ok {
			if c.at != "" && name == c.at {
				c.fired = true
				c.cancel()
			}
			if c.at == "" && name == c.last {
				c.seen = true
			}
		}
	}
	if !c.fired && c.at == "" && c.seen && !isCheck {
		c.fired = true
		c.cancel()
	}
	return c.migrationExecutor.QueryRow(ctx, sql, args...)
}

// migrationAfter returns the migration filename that sorts immediately after
// name, derived from the embedded set the loop itself walks.
func migrationAfter(t *testing.T, name string) string {
	t.Helper()
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for i, n := range names {
		if n == name && i+1 < len(names) {
			return names[i+1]
		}
	}
	return "" // name is the last migration: the caller cancels after the loop instead
}

func TestPG_MigrateKeepsAnAlwaysTriggerWhenTheBootContextIsCancelled(t *testing.T) {
	pool, schema := probeSchemaPool(t)
	ctx := context.Background()

	// Harden the chain trigger the way docs/OPERATIONS.md tells an operator to.
	if _, err := pool.Exec(ctx, `ALTER TABLE audit_events ENABLE ALWAYS TRIGGER `+auditChainTrigger); err != nil {
		t.Skipf("cannot ENABLE ALWAYS as this role (%v); the test needs table ownership", err)
	}
	if got := auditTriggerState(t, pool, auditChainTrigger); got != "A" {
		t.Fatalf("precondition: tgenabled = %q after ENABLE ALWAYS, want 'A'", got)
	}

	// Re-open the trigger-defining files, which revert 'A' to 'O' on their way
	// through, and pick the cancellation point immediately after the last of
	// them.
	chain := chainTriggerMigrations(t)
	unapplyMigrations(t, pool, chain)
	cancelAt := migrationAfter(t, chain[len(chain)-1])

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ex := &cancelAtMigration{migrationExecutor: pool, at: cancelAt, last: chain[len(chain)-1], cancel: cancel}

	err := migrateOn(runCtx, ex, false, migrationFS)
	if err == nil {
		t.Fatalf("migrateOn returned nil; the probe did not reproduce a cancelled run and so cannot test that exit")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("migrateOn failed with %v, want a context.Canceled — the probe is testing a different exit than it claims", err)
	}
	if !ex.fired {
		t.Fatalf("the cancellation point %s was never reached in schema %s; the probe cancelled somewhere else", cancelAt, schema)
	}

	if got := auditTriggerState(t, pool, auditChainTrigger); got != "A" {
		t.Fatalf("tgenabled = %q after a CANCELLED Migrate, want 'A'.\n"+
			"%v committed their DROP TRIGGER + CREATE TRIGGER before the boot context expired, and the deferred "+
			"restore ran on that same expired context — so every statement it needs fails before it reaches the "+
			"server and the operator's ENABLE ALWAYS hardening is gone. It is gone for good: the next boot's capture "+
			"reads this 'O' as the shipped state and those files are already recorded applied. "+
			"docs/OPERATIONS.md promises the hardening survives an upgrade exactly as it is.", got, chain)
	}

	// And the retried boot — the operator's actual next move — still finds 'A'.
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate after the cancelled run: %v", err)
	}
	if got := auditTriggerState(t, pool, auditChainTrigger); got != "A" {
		t.Errorf("tgenabled = %q after the retried Migrate, want 'A'", got)
	}
}

// A deadline that fires INSIDE a migration's statement makes pgx close the connection, so the deferred restore has no
// session to run on: it must open one. The set under test is the shipped one plus a last file that outlasts the deadline.
func TestPG_MigrateKeepsAnAlwaysTriggerWhenTheDeadlineClosesTheSession(t *testing.T) {
	pool, _ := probeSchemaPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE audit_events ENABLE ALWAYS TRIGGER `+auditChainTrigger); err != nil {
		t.Skipf("cannot ENABLE ALWAYS as this role (%v); the test needs table ownership", err)
	}
	chain := chainTriggerMigrations(t)
	unapplyMigrations(t, pool, chain)

	fsys := fstest.MapFS{"migrations/9999_slow.sql": {Data: []byte(`SELECT pg_sleep(60)`)}}
	names, err := ShippedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		data, err := migrationFS.ReadFile("migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		fsys["migrations/"+n] = &fstest.MapFile{Data: data}
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := migrateOn(runCtx, conn, false, fsys); err == nil || !strings.Contains(err.Error(), "9999_slow.sql") {
		t.Fatalf("migrateOn = %v, want the slow file cut off by the deadline", err)
	}
	if !conn.Conn().IsClosed() {
		t.Fatal("the deadline left the migration's session open; the probe tests a different exit than it claims")
	}
	conn.Release() // before the pool is asked again
	if got := auditTriggerState(t, pool, auditChainTrigger); got != "A" {
		t.Fatalf("tgenabled = %q after a deadline closed the migration's session, want 'A'", got)
	}
}
