// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The lost-cut columns reach a database through two files: 0431 on the 0.11 line and 0301, its byte-for-byte copy
// on the 0.10 line. scripts/lib/migration-overlap.py lets 0301 overlap the newer agent_runs files by name; these two
// upgrades are what that allowance rests on. Each ends on the same schema, compared by name, type, nullability and
// default (the columns sit at different positions), and leaves both kept runs' loss generations as they were.
const (
	lostCutNewer = "0431_run_lost_cut.sql"
	lostCutOlder = "0301_run_lost_cut.sql"
)

// lostCutFiles is the shipped set with the 0.10 copy in it: the shipped 0301 when the tree has it, which must be
// 0431 byte for byte, else 0431's bytes under 0301's name.
func lostCutFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, name := range readMigrationNames(t) {
		files[name] = []byte(readMigration(t, name))
	}
	newer, ok := files[lostCutNewer]
	if !ok {
		t.Fatalf("%s is not shipped", lostCutNewer)
	}
	if older, ok := files[lostCutOlder]; ok && !bytes.Equal(older, newer) {
		t.Fatalf("%s is not %s byte for byte: the two upgrade orders could then end differently", lostCutOlder, lostCutNewer)
	}
	files[lostCutOlder] = newer
	return files
}

// lostCutRun is one kept run lost to an outage, as the lost mark leaves it: generation 1, its cut pending or,
// once a stop of that loss was confirmed, cleared.
type lostCutRun struct {
	who     string
	pending bool
}

var lostCutRuns = []lostCutRun{{"lost-cut-pending", true}, {"lost-cut-confirmed", false}}

func (r lostCutRun) id() uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("wardyn-lost-cut/"+r.who))
}

// want is the run's lost_gen and lost_cut_gen as one line.
func (r lostCutRun) want() string {
	if r.pending {
		return r.who + " 1 1"
	}
	return r.who + " 1 -"
}

// migrateLostCutStages migrates a fresh database to first, seeds both runs, then migrates it to the whole set.
func migrateLostCutStages(t *testing.T, files map[string][]byte, first func(name string) bool) *pgxpool.Pool {
	t.Helper()
	pool := pgDatabaseIsolated(t)
	ctx := context.Background()
	stage := func(what string, keep func(string) bool) {
		fsys := fstest.MapFS{}
		for name, data := range files {
			if keep(name) {
				fsys["migrations/"+name] = &fstest.MapFile{Data: data}
			}
		}
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer conn.Release()
		if err := migrateOn(ctx, conn, false, fsys); err != nil {
			t.Fatalf("migrate %s: %v", what, err)
		}
	}
	stage("the first set", first)
	for _, r := range lostCutRuns {
		var cut any
		if r.pending {
			cut = int64(1)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO agent_runs
				(id, created_by, agent, repo, confinement_class, state, spiffe_id, runner_target, lost_at, lost_reason, lost_gen, lost_cut_gen)
			VALUES ($1, $2, 'claude-code', 'acme/widgets', 'CC2', 'RUNNING', $3, 'docker', now(), 'outage', 1, $4)`,
			r.id(), r.who, "spiffe://wardyn.local/run/"+r.id().String(), cut); err != nil {
			t.Fatalf("seed %s: %v", r.who, err)
		}
	}
	stage("this build's set", func(string) bool { return true })
	return pool
}

// lostCutState is bandStateQueries' schema and applied set, and both runs' loss generations, as kind -> lines.
func lostCutState(t *testing.T, pool *pgxpool.Pool) map[string]map[string]bool {
	t.Helper()
	ctx := context.Background()
	out := map[string]map[string]bool{}
	read := func(kind, sql string, args ...any) {
		rows, err := pool.Query(ctx, sql, args...)
		if err != nil {
			t.Fatalf("read %s: %v", kind, err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("read %s: %v", kind, err)
		}
		out[kind] = map[string]bool{}
		for _, l := range lines {
			out[kind][l] = true
		}
	}
	for _, q := range bandStateQueries {
		if q.kind != "seeded run" && q.kind != "seeded audit" {
			read(q.kind, q.sql)
		}
	}
	read("lost cut", `SELECT created_by || ' ' || lost_gen::text || ' ' || COALESCE(lost_cut_gen::text, '-')
		FROM agent_runs WHERE created_by LIKE 'lost-cut-%'`)
	return out
}

// TestPG_LostCutBothUpgradeOrders: F1 is a 0.10.6 database (every file below band 0400, 0301 among them) upgraded to
// this build; F2 is an 0.11 database that already ran 0431, where 0301 arrives late. Both hold a kept run with its
// cut pending and one with its cut confirmed. They must end on one schema and applied set, and each run keeps its
// generation: the late file's UPDATE finds no run still at lost_gen 0, so the pending cut stays pending (the
// copy-out door stays shut) and the confirmed one stays cleared (the door stays open).
func TestPG_LostCutBothUpgradeOrders(t *testing.T) {
	files := lostCutFiles(t)
	f1 := lostCutState(t, migrateLostCutStages(t, files, func(name string) bool { return name < "0400" }))
	f2 := lostCutState(t, migrateLostCutStages(t, files, func(name string) bool { return name != lostCutOlder }))
	if diff := diffBandOrderStates(f1, f2); len(diff) > 0 {
		t.Errorf("the late %s ends differently from the 0.10.6 upgrade (\"lexical\" is the 0.10.6 one):\n%s", lostCutOlder, strings.Join(diff, "\n"))
	}
	want := map[string]bool{}
	for _, r := range lostCutRuns {
		want[r.want()] = true
	}
	for name, st := range map[string]map[string]map[string]bool{"F1 (0.10.6 upgraded)": f1, "F2 (0301 late)": f2} {
		if got := st["lost cut"]; !maps.Equal(got, want) {
			t.Errorf("%s: runs' lost_gen and lost_cut_gen = %v, want %v", name, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
		for _, col := range []string{"agent_runs.lost_gen bigint not null default 0", "agent_runs.lost_cut_gen bigint"} {
			if !st["column"][col] {
				t.Errorf("%s: no column %q", name, col)
			}
		}
		if !st["applied"][lostCutOlder] || !st["applied"][lostCutNewer] {
			t.Errorf("%s: schema_migrations lacks %s or %s", name, lostCutOlder, lostCutNewer)
		}
	}
}
