// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// TestThreeReplicasGoneWithinOneCycle_PG: deterministic claiming across three replicas. With three replicas on one
// database, a connected runner's run whose container was reported absent over 30 seconds ago, and whose watcher
// lease is stale, ends FAILED (gone) in one sweep by each replica, whichever place the holder of the runner's session
// takes in that round. The other two replicas have peering and a holder row that routes the runner to the holder, and
// still neither claim the run nor check its sandbox, before the holder's sweep or after it; the run has one run.lost
// row. It starts past the first absent report and its confirmation, so it does not measure the time from the
// container's removal to the run's end: TestThreeReplicasGoneFromAFreshRemoval_PG does.
func TestThreeReplicasGoneWithinOneCycle_PG(t *testing.T) {
	for holderAt := range 3 {
		t.Run(fmt.Sprintf("the holder sweeps %d of 3", holderAt+1), func(t *testing.T) {
			g := goneProbeFixture(t, t.Context())
			ctx := t.Context()
			if err := g.st.SetRunAgentExecID(ctx, g.run.ID, "exec-1"); err != nil {
				t.Fatal(err)
			}
			// The container is gone: a check found it absent over 30 s ago, and the run's watcher lease is stale.
			g.exec(`UPDATE agent_runs SET sandbox_absent_at=now()-interval '31 seconds', watcher_heartbeat=now()-interval '1 hour' WHERE id=$1`)
			replicas := g.holdThreeReplicas(holderAt)
			checks := 0
			for i, srv := range replicas {
				if err := srv.sweepRunWatchers(ctx); err != nil {
					t.Fatalf("sweep %d: %v", i+1, err)
				}
				switch n := g.gp.calls(); {
				case i < holderAt && n != 0:
					t.Fatalf("sweep %d, before the holder's: %d status checks of the run's sandbox, want 0", i+1, n)
				case i == holderAt:
					checks = n
				case i > holderAt && n != checks:
					t.Fatalf("sweep %d, after the holder's: %d status checks of the run's sandbox, want %d", i+1, n, checks)
				}
			}
			g.checkGoneEnd(g.getRun())
		})
	}
}

// holdThreeReplicas gives g.srv the live session to the rig's runner, writes the holder row that routes the runner to
// it, and returns three replicas on the one database with g.srv at place holderAt. The other two have peering and a
// session of neither.
func (g *goneProbe) holdThreeReplicas(holderAt int) []*Server {
	g.t.Helper()
	ctx := g.t.Context()
	g.holdSession()
	var session uuid.UUID
	if err := g.pool.QueryRow(ctx, `SELECT session_id FROM runner_inventories WHERE runner_id=$1`, g.rn.ID).Scan(&session); err != nil {
		g.t.Fatal(err)
	}
	if ok, err := g.st.ClaimRunnerSessionHolder(ctx, g.rn.ID, session, "holder", "https://holder.invalid"); err != nil || !ok {
		g.t.Fatalf("the holder row for session %s: wrote=%v err=%v", session, ok, err)
	}
	var replicas []*Server
	for range 2 {
		cfg := g.cfg
		peerShape(newPeerConfig())(&cfg)
		replicas = append(replicas, New(cfg))
	}
	return slices.Insert(replicas, holderAt, g.srv)
}

// gatedStatus is the gone rig's runner with the status call of a probe held at the test's door once on is set: each
// call that arrives says so on arrive and then waits for a release (or for stop, which ends the test), so the test
// decides which probe is answered, and when.
type gatedStatus struct {
	*goneProbeRunner
	on      atomic.Bool
	arrive  chan struct{}
	release chan struct{}
	stop    chan struct{}
}

func (r *gatedStatus) Status(ctx context.Context, ref string) (runner.Status, error) {
	if r.on.Load() {
		select {
		case r.arrive <- struct{}{}:
		default:
		}
		select {
		case <-r.release:
		case <-r.stop:
		}
	}
	return r.goneProbeRunner.Status(ctx, ref)
}

// goneFromAFreshRemoval starts from a container just removed: no absence stamp, and a watcher lease no replica holds.
// The holder's sweep makes the first absent check, which stamps the run, and its watcher then makes the confirming
// checks. The time each check decides on (the database time it reads before its status call) is the test's, never the
// wall clock's: it is frozen at the first check's own reading, which is before the stamp, so no check is due however
// long the runner stalls. The watcher's probes are then stepped one at a time through gatedStatus. A probe reads its
// time before its status call, so the test sets the time while the probe before it is held, and the next probe holds
// the new time at the door. The run must be RUNNING after a probe answered at the stored stamp plus
// store.RunnerSandboxGoneAfter less a millisecond, and must end on the one probe answered at the stamp plus
// store.RunnerSandboxGoneAfter: no further probe is let through. The wall-clock waits only fail a test that hangs.
// replicas is how many replicas share the database, the holder at holderAt.
func goneFromAFreshRemoval(t *testing.T, replicas, holderAt int) {
	prev := reconcileWatchIntervalNS.Swap(int64(5 * time.Millisecond))
	t.Cleanup(func() { reconcileWatchIntervalNS.Store(prev) })
	g := goneProbeFixture(t, t.Context())
	ctx := t.Context()
	if err := g.st.SetRunAgentExecID(ctx, g.run.ID, "exec-1"); err != nil {
		t.Fatal(err)
	}
	g.exec(`UPDATE agent_runs SET sandbox_absent_at=NULL, watcher_heartbeat=now()-interval '1 hour' WHERE id=$1`)
	gate := &gatedStatus{goneProbeRunner: g.gp, arrive: make(chan struct{}, 64), release: make(chan struct{}), stop: make(chan struct{})}
	t.Cleanup(func() { close(gate.stop) })
	g.srv.cfg.Runner = gate
	var frozen atomic.Pointer[time.Time]
	databaseNow := g.srv.cfg.Store.(store.PG).DatabaseNow // read before the override: the database's own clock
	moveDBClock(t, g.srv, func() time.Time {
		if at := frozen.Load(); at != nil {
			return *at
		}
		at, err := databaseNow(ctx)
		if err != nil {
			return time.Time{} // the test's context ended
		}
		frozen.CompareAndSwap(nil, &at) // the first check's reading, taken before it stamps the run, is every later one
		return *frozen.Load()
	})
	sweepers := []*Server{g.srv}
	if replicas == 3 {
		sweepers = g.holdThreeReplicas(holderAt)
	} else {
		g.holdSession()
		holderAt = 0
	}
	if g.stamped() {
		t.Fatal("the run was stamped absent before any check")
	}
	for i, srv := range sweepers {
		if err := srv.sweepRunWatchers(ctx); err != nil {
			t.Fatalf("sweep %d: %v", i+1, err)
		}
		if i < holderAt && g.gp.calls() != 0 {
			t.Fatalf("sweep %d, before the holder's: %d status checks of the run's sandbox, want 0", i+1, g.gp.calls())
		}
	}
	stamp := g.stampAt()
	if stamp == nil {
		t.Fatal("the holder's sweep made no first absent check")
	}
	arrived := func(what string) {
		t.Helper()
		select {
		case <-gate.arrive:
		case <-time.After(10 * time.Second):
			t.Fatalf("no probe reached its status call: %s", what)
		}
	}
	let := func(what string) {
		t.Helper()
		select {
		case gate.release <- struct{}{}:
		case <-time.After(10 * time.Second):
			t.Fatalf("the held probe did not take its release: %s", what)
		}
	}
	justBefore := stamp.Add(store.RunnerSandboxGoneAfter - time.Millisecond)
	due := stamp.Add(store.RunnerSandboxGoneAfter)

	gate.on.Store(true)
	arrived("the first held probe")
	frozen.Store(&justBefore) // the probe held now read the old time; the next one reads this
	let("the first held probe")
	arrived("a probe on the just-before-expiry time")
	let("a probe on the just-before-expiry time") // answered at the last instant before the window is spent
	arrived("the probe after it")                 // so the one before it has finished its record
	g.checkStillRunning()
	if now := g.stampAt(); !sameAt(now, stamp) {
		t.Fatalf("the stamp moved from %v to %v while the watcher kept checking", stamp, now)
	}
	frozen.Store(&due)
	let("the probe held before the due time")
	arrived("a probe on the due time")
	let("the one probe on the due time") // the only eligible answer: any second probe stays held at its door
	g.awaitGoneEnd()
}

// TestThreeReplicasGoneFromAFreshRemoval_PG: from a container just removed, the run's end takes the same time on three
// replicas as on one. The first absent check stamps the run and the confirming check ends it once
// store.RunnerSandboxGoneAfter has passed on the database's clock (here a clock the test holds), wherever the holder of the runner's session sweeps
// in that round; before, no test began at the removal, so none could tell a run that waited out extra cycles.
func TestThreeReplicasGoneFromAFreshRemoval_PG(t *testing.T) {
	t.Run("a single holder", func(t *testing.T) { goneFromAFreshRemoval(t, 1, 0) })
	for holderAt := range 3 {
		t.Run(fmt.Sprintf("the holder sweeps %d of 3", holderAt+1), func(t *testing.T) { goneFromAFreshRemoval(t, 3, holderAt) })
	}
}
