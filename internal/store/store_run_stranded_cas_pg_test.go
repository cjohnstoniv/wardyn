// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_UpdateRunStateIfStranded: a sweep's end of a run it judged stranded lands only while the run still
// holds the sandbox reference and exec id the sweep read, no watcher heartbeat is younger than the age asked for, and,
// for a claimed run, the heartbeat is still the claim's.
func TestPG_UpdateRunStateIfStranded(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	stale := time.Minute
	seed := func() types.AgentRun {
		r := newRun(types.RunRunning)
		r.SandboxRef = "sbx"
		return persistRun(t, ctx, pool, r)
	}
	end := func(r types.AgentRun, from types.RunState, ref, exec string, staleAfter time.Duration) (bool, error) {
		return pg.UpdateRunStateIfStranded(ctx, r.ID, from, types.RunFailed, ref, exec, time.Time{}, staleAfter)
	}

	// (a) the snapshot still holds: it lands.
	a := seed()
	if ok, err := end(a, types.RunRunning, "sbx", "", 0); err != nil || !ok {
		t.Fatalf("end on the snapshot it read = %v, %v; want it to land", ok, err)
	}
	// The dispatcher that lost the run records nothing on it: its write says the run is not there to track.
	if err := pg.SetRunAgentExecID(ctx, a.ID, "exec-late"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an exec id recorded after the end = %v; want ErrNotFound", err)
	}
	if got, err := pg.GetRun(ctx, a.ID); err != nil || got.State != types.RunFailed || got.AgentExecID != "" {
		t.Fatalf("run after the late exec id = %v %q, %v; want FAILED with none", got.State, got.AgentExecID, err)
	}

	// (b) the dispatcher recorded its exec after the read: it does not land, and the run stays RUNNING.
	b := seed()
	if err := pg.SetRunAgentExecID(ctx, b.ID, "exec-1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := end(b, types.RunRunning, "sbx", "", 0); err != nil || ok {
		t.Fatalf("end after the exec was recorded = %v, %v; want it refused", ok, err)
	}
	if got, err := pg.GetRun(ctx, b.ID); err != nil || got.State != types.RunRunning {
		t.Fatalf("run after the refused end = %v, %v; want RUNNING", got.State, err)
	}
	if ok, err := end(b, types.RunRunning, "other", "exec-1", 0); err != nil || ok {
		t.Fatalf("end on a different sandbox reference = %v, %v; want it refused", ok, err)
	}

	// (c) with an age asked for, a watcher that beat since the read keeps the run; a stale one does not.
	c := seed()
	if err := pg.HeartbeatRunWatcher(ctx, c.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if ok, err := end(c, types.RunRunning, "sbx", "", stale); err != nil || ok {
		t.Fatalf("end under a fresh watcher = %v, %v; want it refused", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat = now() - interval '1 hour' WHERE id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := end(c, types.RunRunning, "sbx", "", stale); err != nil || !ok {
		t.Fatalf("end under a stale watcher = %v, %v; want it to land", ok, err)
	}

	// (d) a queued run is never left this way.
	d := seed()
	if ok, err := end(d, types.RunQueued, "sbx", "", 0); err == nil || ok {
		t.Fatalf("end from QUEUED = %v, %v; want an error", ok, err)
	}

	// (e) a claimed run is ended on the claim's own heartbeat, and never once anything has stamped it since, however
	// old that stamp is by then.
	claimed := func() (types.AgentRun, time.Time) {
		t.Helper()
		r := seed()
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat = now() - interval '1 hour' WHERE id = $1`, r.ID); err != nil {
			t.Fatal(err)
		}
		runs, stamp, err := pg.ClaimStaleRunWatchers(ctx, "sweep", stale, nil)
		if err != nil || !slices.ContainsFunc(runs, func(c types.AgentRun) bool { return c.ID == r.ID }) {
			t.Fatalf("claim = %d runs, %v; want the stale run in it", len(runs), err)
		}
		return r, stamp
	}
	endClaimed := func(r types.AgentRun, stamp time.Time) (bool, error) {
		return pg.UpdateRunStateIfStranded(ctx, r.ID, types.RunRunning, types.RunFailed, "sbx", "", stamp, 0)
	}
	quiet, stamp := claimed()
	if ok, err := endClaimed(quiet, stamp); err != nil || !ok {
		t.Fatalf("end of a claimed run nothing stamped = %v, %v; want it to land", ok, err)
	}
	live, stamp := claimed()
	if err := pg.HeartbeatRunWatcher(ctx, live.ID, "dispatcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat = watcher_heartbeat - interval '10 minutes' WHERE id = $1`, live.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := endClaimed(live, stamp); err != nil || ok {
		t.Fatalf("end of a claimed run its dispatcher stamped since = %v, %v; want it refused", ok, err)
	}
	kept, stamp := claimed()
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now() WHERE id = $1`, kept.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := endClaimed(kept, stamp); err != nil || ok {
		t.Fatalf("end of a claimed run kept since = %v, %v; want it refused", ok, err)
	}

	// (f) an end with no snapshot is held off a kept run too, and lands with the agent's exit on any other.
	exit := 3
	if ok, err := pg.UpdateRunStateIfNotKept(ctx, kept.ID, types.RunRunning, types.RunFailed, &exit); err != nil || ok {
		t.Fatalf("end with no snapshot of a kept run = %v, %v; want it refused", ok, err)
	}
	e := seed()
	if ok, err := pg.UpdateRunStateIfNotKept(ctx, e.ID, types.RunRunning, types.RunFailed, &exit); err != nil || !ok {
		t.Fatalf("end with no snapshot = %v, %v; want it to land", ok, err)
	}
	if got, err := pg.GetRun(ctx, e.ID); err != nil || got.State != types.RunFailed || got.ExitCode == nil || *got.ExitCode != exit {
		t.Fatalf("run after it = %v exit %v, %v; want FAILED with exit %d", got.State, got.ExitCode, err, exit)
	}
}
