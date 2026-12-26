// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run bound to a person's own runner that the runner never received (wardynd stopped between the
// create and the dispatch) is finalized by the undispatched reaper like any other run never dispatched,
// freeing its runner's place. One whose task may have been sent is left to the runner's own exit receipt, until the
// runner's inventory, from a session begun once the run's dispatcher was long silent, holds nothing of the run.
func TestPG_UndispatchedLocalRunIsFinalizedOnlyWhenItsRunnerNeverHadIt(t *testing.T) {
	e := newPlacementEnv(t)
	ctx := context.Background()
	laptop := e.laptop(e.personP, 4000, 8192, types.CC1, types.CC2)
	stranded := func() uuid.UUID {
		t.Helper()
		id, at := uuid.New(), time.Now().UTC().Add(-undispatchedGrace-time.Minute)
		if _, err := e.pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: at, UpdatedAt: at, CreatedBy: e.personP, Agent: "claude-code",
			ConfinementClass: types.CC2, State: types.RunPending, SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker",
			Placement: types.PlacementLocal, EvidenceSource: types.RunEvidenceRunnerAsserted, RunnerID: &laptop}); err != nil {
			t.Fatal(err)
		}
		// No live process holds it: the one that created it is gone.
		if _, err := e.pool.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat = $2 WHERE id = $1`, id, at); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want map[uuid.UUID]types.RunState) {
		t.Helper()
		if err := e.srv.finalizeUndispatchedRuns(ctx); err != nil {
			t.Fatal(err)
		}
		for id, state := range want {
			if got, _ := e.pg.GetRun(ctx, id); got.State != state {
				t.Errorf("%s: run is %s, want %s", when, got.State, state)
			}
		}
	}
	neverHad, unsent, held, bound := stranded(), stranded(), stranded(), stranded()
	for _, id := range []uuid.UUID{unsent, held, bound} {
		exec(`INSERT INTO runner_executions(run_id, runner_id, generation, operation) VALUES ($1, $2, $3, 'exec')`, id, laptop, uuid.New())
	}
	exec(`UPDATE runner_executions SET exec_id = 'exec-1' WHERE run_id = $1`, bound)
	kept := map[uuid.UUID]types.RunState{unsent: types.RunPending, held: types.RunPending, bound: types.RunPending}
	check("no inventory", kept)
	if got, _ := e.pg.GetRun(ctx, neverHad); got.State != types.RunFailed {
		t.Errorf("a local run its runner never received is %s past the dispatch grace, want FAILED", got.State)
	}

	exec(`DELETE FROM runner_inventories WHERE runner_id = $1`, laptop)
	exec(`INSERT INTO runner_inventories(runner_id, session_id, owner, complete, created_at)
		SELECT $1, $2, $3, true, watcher_heartbeat + interval '1 minute' FROM agent_runs WHERE id = $4`, laptop, uuid.New(), e.personP, unsent)
	exec(`INSERT INTO runner_inventory_observations(runner_id, run_id, assertion) VALUES ($1, $2, '{}')`, laptop, held)
	check("a session begun while the dispatcher could still be alive", kept)

	exec(`UPDATE runner_inventories SET created_at = clock_timestamp(), complete = false WHERE runner_id = $1`, laptop)
	check("an inventory still arriving", kept)

	exec(`UPDATE runner_inventories SET complete = true WHERE runner_id = $1`, laptop)
	check("a complete later inventory", map[uuid.UUID]types.RunState{unsent: types.RunFailed, held: types.RunPending, bound: types.RunPending})
}

// A runner that reconnected right after its run's dispatcher died has reported before anything could be concluded from
// it, and reports again only on a fresh session. The reaper ends the session once, and the next one's READY decides, not
// the next periodic pass.
func TestPG_AnInterruptedStartAsksItsRunnerToReportAgain(t *testing.T) {
	f := newAdmissionFixture(t)
	id, at := uuid.New(), time.Now().UTC().Add(-undispatchedGrace-time.Minute)
	if _, err := f.st.CreateRun(f.ctx, types.AgentRun{ID: id, CreatedAt: at, UpdatedAt: at, CreatedBy: f.run.CreatedBy, Agent: "claude-code",
		ConfinementClass: types.CC2, State: types.RunPending, SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker",
		Placement: types.PlacementLocal, EvidenceSource: types.RunEvidenceRunnerAsserted, RunnerID: &f.rn.ID}); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(f.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	reap := func() types.RunState {
		t.Helper()
		if err := f.srv.finalizeUndispatchedRuns(f.ctx); err != nil {
			t.Fatal(err)
		}
		run, err := f.st.GetRun(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return run.State
	}
	exec(`INSERT INTO runner_executions(run_id, runner_id, generation, operation) VALUES ($1, $2, $3, 'exec')`, id, f.rn.ID, uuid.New())
	first := f.connect(t, nil, f.liveRow())
	if !f.waitReady(first) {
		t.Fatalf("the first session never became ready: %v", first.result())
	}
	// The inventory first: the pass this READY began may still run, and decides nothing while the heartbeat is fresh.
	exec(`UPDATE runner_inventories SET created_at = now() - interval '4 minutes' WHERE runner_id = $1`, f.rn.ID)
	exec(`UPDATE agent_runs SET watcher_heartbeat = now() - interval '5 minutes' WHERE id = $1`, id)
	if got := reap(); got != types.RunPending {
		t.Fatalf("on an inventory begun a minute after the last heartbeat the run is %s, want it kept PENDING", got)
	}
	select {
	case <-first.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner's session was not ended, so it never reports again")
	}
	second := f.connect(t, nil, f.liveRow())
	if !f.waitReady(second) {
		t.Fatalf("the second session never became ready: %v", second.result())
	}
	haWait(t, 10*time.Second, "the run ended on a fresh inventory without it", func() bool {
		run, err := f.st.GetRun(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return run.State == types.RunFailed
	})
	if !f.waitReady(second) {
		t.Error("the fresh session was ended too")
	}
}

// offlineRunner answers every agent probe as a runner that is offline does.
type offlineRunner struct{ runner.Runner }

func (offlineRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return runner.Status{}, runner.ErrRunnerOffline
}

// An interactive run on a person's own runner has no task, so no execution row, only its sandbox on
// the runner. With the runner offline past the watcher's probe-error ceiling (a closed laptop) the
// watcher gives up and finalizes, and the run must be left for its runner all the same.
func TestPG_InteractiveLocalRunSurvivesItsRunnerBeingOffline(t *testing.T) {
	e := newPlacementEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	laptop := e.laptop(e.personP, 4000, 8192, types.CC1, types.CC2)
	id, at := uuid.New(), time.Now().UTC()
	ref := "runner:" + laptop.String() + ":sandbox"
	if _, err := e.pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: at, UpdatedAt: at, CreatedBy: e.personP, Agent: "claude-code",
		ConfinementClass: types.CC2, State: types.RunRunning, SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker",
		Placement: types.PlacementLocal, EvidenceSource: types.RunEvidenceRunnerAsserted, RunnerID: &laptop, Interactive: true, SandboxRef: ref}); err != nil {
		t.Fatal(err)
	}
	e.srv.cfg.Runner = offlineRunner{Runner: e.srv.cfg.Runner}
	// Each look at the clock is 16 minutes on: the second failed probe is past the 30-minute ceiling.
	var looks atomic.Int64
	e.srv.cfg.Now = func() time.Time { return at.Add(time.Duration(looks.Add(1)) * 16 * time.Minute) }
	prev := reconcileWatchIntervalNS.Swap(int64(time.Millisecond))
	defer reconcileWatchIntervalNS.Store(prev)
	if e.srv.reconcileWatch(ctx, id, ref, ""); ctx.Err() != nil {
		t.Fatal("the watcher never reached its probe-error ceiling")
	}
	got, err := e.pg.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.RunRunning {
		t.Errorf("an interactive run on the person's own runner is %s (%q) after its runner was offline, want it left RUNNING", got.State, got.FailureHint)
	}
}
