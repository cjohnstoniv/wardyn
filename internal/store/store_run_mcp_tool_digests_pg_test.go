// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for run_mcp_tool_digests: the first digest of a tool is kept and answered on every
// later record, each server of a run has a cap of its own, and a run's rows go with it. Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// toolHash is the n-th tool's name hash: 64 lower-case hex digits.
func toolHash(n int) string { return fmt.Sprintf("%064x", n) }

// toolDigest is a descriptor digest made of the hex digit c.
func toolDigest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func TestRecordRunMCPToolDigestsKeepsFirst(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))

	got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "files", []store.MCPToolDigest{
		{NameSHA256: toolHash(1), Digest: toolDigest("a")}, {NameSHA256: toolHash(2), Digest: toolDigest("b")}})
	if err != nil || len(got) != 2 || got[toolHash(1)] != toolDigest("a") || got[toolHash(2)] != toolDigest("b") {
		t.Fatalf("first record = %v, %v; want both names answered with their own digest", got, err)
	}

	// A later report with other digests, and one new name, answers the first digests and keeps the new one.
	got, err = pg.RecordRunMCPToolDigests(ctx, run.ID, "files", []store.MCPToolDigest{
		{NameSHA256: toolHash(1), Digest: toolDigest("c")}, {NameSHA256: toolHash(3), Digest: toolDigest("d")}})
	if err != nil || got[toolHash(1)] != toolDigest("a") || got[toolHash(3)] != toolDigest("d") || len(got) != 2 {
		t.Fatalf("second record = %v, %v; want the first digest of name 1 and the new name 3", got, err)
	}

	// Another server key of the same run is its own.
	got, err = pg.RecordRunMCPToolDigests(ctx, run.ID, "docs", []store.MCPToolDigest{{NameSHA256: toolHash(1), Digest: toolDigest("e")}})
	if err != nil || got[toolHash(1)] != toolDigest("e") {
		t.Fatalf("another server = %v, %v; want its own first digest", got, err)
	}

	// A name repeated in one report counts once, at its first entry.
	got, err = pg.RecordRunMCPToolDigests(ctx, run.ID, "dup", []store.MCPToolDigest{
		{NameSHA256: toolHash(9), Digest: toolDigest("1")}, {NameSHA256: toolHash(9), Digest: toolDigest("2")}})
	if err != nil || got[toolHash(9)] != toolDigest("1") {
		t.Fatalf("repeated name = %v, %v; want its first entry", got, err)
	}
}

func TestRecordRunMCPToolDigestsServerCap(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))

	all := make([]store.MCPToolDigest, store.MaxRunMCPToolDigestsPerServer)
	for i := range all {
		all[i] = store.MCPToolDigest{NameSHA256: toolHash(i + 1), Digest: toolDigest("a")}
	}
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "files", all); err != nil || len(got) != len(all) {
		t.Fatalf("filling the cap = %d answers, %v; want %d", len(got), err, len(all))
	}

	// The next new name of the server is unanswered; a name already stored still is, and uses no room.
	extra := toolHash(store.MaxRunMCPToolDigestsPerServer + 1)
	got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "files", []store.MCPToolDigest{
		{NameSHA256: extra, Digest: toolDigest("b")}, {NameSHA256: toolHash(1), Digest: toolDigest("b")}})
	if err != nil {
		t.Fatalf("past the cap: %v", err)
	}
	if _, ok := got[extra]; ok || got[toolHash(1)] != toolDigest("a") || len(got) != 1 {
		t.Fatalf("past the cap = %v; want only the stored name 1, answered with its first digest", got)
	}

	// Another server of the same run still records.
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "docs", []store.MCPToolDigest{{NameSHA256: extra, Digest: toolDigest("c")}}); err != nil || got[extra] != toolDigest("c") {
		t.Fatalf("another server past the first's cap = %v, %v; want it recorded", got, err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1 AND server_key = 'files'`, run.ID).Scan(&n); err != nil || n != store.MaxRunMCPToolDigestsPerServer {
		t.Fatalf("rows of the full server = %d, %v; want %d", n, err, store.MaxRunMCPToolDigestsPerServer)
	}
}

// A run's servers together are capped too: names past the run's room are left out, and a run that holds the most
// still answers the rows it holds.
func TestRecordRunMCPToolDigestsRunCap(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))

	names := func(n int) []store.MCPToolDigest {
		out := make([]store.MCPToolDigest, n)
		for i := range out {
			out[i] = store.MCPToolDigest{NameSHA256: toolHash(i + 1), Digest: toolDigest("a")}
		}
		return out
	}
	full := store.MaxRunMCPToolDigestsPerRun / store.MaxRunMCPToolDigestsPerServer
	for i := range full - 1 {
		if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, fmt.Sprintf("s%d", i), names(store.MaxRunMCPToolDigestsPerServer)); err != nil || len(got) != store.MaxRunMCPToolDigestsPerServer {
			t.Fatalf("server %d = %d answers, %v; want %d", i, len(got), err, store.MaxRunMCPToolDigestsPerServer)
		}
	}
	// The last server asks for more than the run has room for: only the room is kept.
	room := store.MaxRunMCPToolDigestsPerRun - (full-1)*store.MaxRunMCPToolDigestsPerServer
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "last", names(room-12)); err != nil || len(got) != room-12 {
		t.Fatalf("a server short of the run's room = %d answers, %v; want %d", len(got), err, room-12)
	}
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "more", names(100)); err != nil || len(got) != 12 {
		t.Fatalf("a server past the run's room = %d answers, %v; want the 12 that fit", len(got), err)
	}
	// Now the run holds the most: a new name is kept nowhere, even under a new server key, but a name the run
	// already holds is still answered, so a proxy that lost its cache reads back every first digest.
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "invented", names(1)); err != nil || len(got) != 0 {
		t.Fatalf("a new name in a full run = %v, %v; want no answer", got, err)
	}
	if got, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "s0", names(store.MaxRunMCPToolDigestsPerServer)); err != nil || len(got) != store.MaxRunMCPToolDigestsPerServer {
		t.Fatalf("the stored names of a full run = %d answers, %v; want all %d", len(got), err, store.MaxRunMCPToolDigestsPerServer)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1`, run.ID).Scan(&n); err != nil || n != store.MaxRunMCPToolDigestsPerRun {
		t.Fatalf("rows of the run = %d, %v; want %d", n, err, store.MaxRunMCPToolDigestsPerRun)
	}
}

// Recorders racing on one server never hold more rows than the cap, and every name has one first digest.
func TestRecordRunMCPToolDigestsCapIsExactUnderConcurrency(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))

	const workers = 8
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen := make([]store.MCPToolDigest, 100)
			for i := range seen {
				seen[i] = store.MCPToolDigest{NameSHA256: toolHash(w*100 + i + 1), Digest: toolDigest("a")}
			}
			for range 2 {
				if _, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "files", seen); err != nil {
					t.Errorf("worker %d: %v", w, err)
				}
			}
		}()
	}
	wg.Wait()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1`, run.ID).Scan(&n); err != nil || n != store.MaxRunMCPToolDigestsPerServer {
		t.Fatalf("rows after %d workers asking for %d names = %d, %v; want exactly the cap %d", workers, workers*100, n, err, store.MaxRunMCPToolDigestsPerServer)
	}
}

func TestRunMCPToolDigestsGoWithTheRun(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if _, err := pg.RecordRunMCPToolDigests(ctx, run.ID, "files", []store.MCPToolDigest{{NameSHA256: toolHash(1), Digest: toolDigest("a")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM agent_runs WHERE id = $1`, run.ID); err != nil {
		t.Fatalf("delete the run: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1`, run.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows left after the run went = %d, %v; want 0", n, err)
	}
}
