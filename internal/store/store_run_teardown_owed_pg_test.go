// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A KILLED run leaves ListRunsToEndBy, as it leaves ListNonTerminalRunsBy, unless it carries the teardown owed mark;
// the mark keeps it listed until it is cleared. Another creator's runs are never listed.
func TestPG_TeardownOwedKeepsAKilledRunListed(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	live := manifestRun(t, pool, "service:ops-bot")
	killed := manifestRun(t, pool, "service:ops-bot")
	other := manifestRun(t, pool, "service:other-bot")
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = $2 WHERE id = $1`, killed, string(types.RunKilled)); err != nil {
		t.Fatal(err)
	}
	listed := func() []uuid.UUID {
		t.Helper()
		runs, err := pg.ListRunsToEndBy(ctx, "service:ops-bot")
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]uuid.UUID, 0, len(runs))
		for _, r := range runs {
			ids = append(ids, r.ID)
		}
		return ids
	}

	if got := listed(); !slices.Equal(got, []uuid.UUID{live}) {
		t.Fatalf("before the mark: %v, want only the live run %s", got, live)
	}
	for range 2 {
		if err := pg.MarkTeardownOwed(ctx, killed); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.MarkTeardownOwed(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 2 || !slices.Contains(got, live) || !slices.Contains(got, killed) {
		t.Fatalf("with the mark: %v, want the live run and the marked KILLED run", got)
	}
	for range 2 {
		if err := pg.ClearTeardownOwed(ctx, killed); err != nil {
			t.Fatal(err)
		}
	}
	if got := listed(); !slices.Equal(got, []uuid.UUID{live}) {
		t.Fatalf("after the clear: %v, want only the live run %s", got, live)
	}
}

// Migration 0712 marks a service identity's KILLED run that an earlier release left with no mark when the database
// still shows its teardown unfinished, by each of the four signs, and leaves every other run alone: a killed run
// whose last run.kill row succeeded, one with nothing unfinished, a person's run and a service run that completed.
func TestPG_TeardownOwedBackfillMarksUnfinishedKills(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := func(owner string, state types.RunState, ref string) uuid.UUID {
		t.Helper()
		id := manifestRun(t, pool, owner)
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = $2, sandbox_ref = $3 WHERE id = $1`, id, string(state), ref); err != nil {
			t.Fatal(err)
		}
		return id
	}
	kill := func(id uuid.UUID, outcome string) {
		t.Helper()
		// Through audit_append, the one way a row enters the log.
		var seq int64
		if err := pool.QueryRow(ctx, `SELECT seq FROM audit_append(gen_random_uuid(), now(), $1, 'human', 'sec-admin',
			'run.kill', '', $2, '', '{}')`, id, outcome).Scan(&seq); err != nil {
			t.Fatal(err)
		}
	}
	const svc = "service:ops-bot"
	sandboxLeft := run(svc, types.RunKilled, "sbx-left")
	revokeOwed := run(svc, types.RunKilled, "")
	if err := pg.MarkRevokeOwed(ctx, revokeOwed); err != nil {
		t.Fatal(err)
	}
	proxyLeft := run(svc, types.RunKilled, "")
	if _, err := pool.Exec(ctx, `INSERT INTO run_proxy_configs (run_id, sealed) VALUES ($1, '\x00')`, proxyLeft); err != nil {
		t.Fatal(err)
	}
	killFailed := run(svc, types.RunKilled, "")
	kill(killFailed, "failure")
	repaired := run(svc, types.RunKilled, "")
	kill(repaired, "failure")
	kill(repaired, "success")
	finished := run(svc, types.RunKilled, "")
	kill(finished, "success")
	person := run("alice", types.RunKilled, "sbx-person")
	completed := run(svc, types.RunCompleted, "sbx-completed")

	execMigrationFile(t, pool, "0712_agent_runs_teardown_owed.sql")

	want := map[uuid.UUID]bool{sandboxLeft: true, revokeOwed: true, proxyLeft: true, killFailed: true,
		repaired: false, finished: false, person: false, completed: false}
	for id, w := range want {
		var got bool
		if err := pool.QueryRow(ctx, `SELECT teardown_owed_at IS NOT NULL FROM agent_runs WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("run %s owed = %v after the migration, want %v", id, got, w)
		}
	}
	runs, err := pg.ListRunsToEndBy(ctx, svc)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 4 {
		t.Errorf("ListRunsToEndBy after the migration = %d runs, want the 4 marked", len(runs))
	}
}
