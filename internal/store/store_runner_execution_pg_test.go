// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

func TestPG_RunnerExitAtomicReceiptAndGenerationBarrier(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	gen := uuid.New()
	ref := "runner:" + rn.ID.String() + "/agent"
	if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, gen, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	exit := runnerwire.AgentExit{Generation: gen, ExecID: "exec-1", Ref: ref, Code: 0, ObservedAt: time.Now().Add(-time.Hour)}
	if _, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("unbound handle accepted: %v", err)
	}
	if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, gen, "exec-1"); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("seal unavailable")
	if _, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, func(context.Context, types.AuditEvent) (types.AuditEvent, error) { return types.AuditEvent{}, fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil || got.State != types.RunRunning {
		t.Fatalf("failed seal transitioned: %s %v", got.State, err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest)
			if err != nil {
				t.Error(err)
			}
			if ok {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d", accepted.Load())
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND action='run.complete'`, run.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("audit count %d %v", count, err)
	}
	var paired bool
	if err := pool.QueryRow(ctx, `SELECT a."time" = r.ended_at FROM audit_events a, agent_runs r WHERE a.run_id=$1 AND a.action='run.complete' AND r.id=a.run_id`, run.ID).Scan(&paired); err != nil || !paired {
		t.Fatalf("the run's ended_at is not the run.complete row's time: %v %v", paired, err)
	}
	calls := 0
	tail := func(context.Context, types.AgentRun, runnerwire.AgentExit) error { calls++; return fail }
	if err := st.RetryRunnerExitTail(ctx, rn.ID, run.ID, gen, tail); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	// Even a separate lifecycle writer moving the run back to RUNNING cannot
	// issue a new generation while accepted old teardown is outstanding.
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='RUNNING' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	next := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, gen, next, runnerwire.MethodStart); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("incomplete tail bypassed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='COMPLETED' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RetryRunnerExitTail(ctx, rn.ID, run.ID, gen, func(context.Context, types.AgentRun, runnerwire.AgentExit) error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='RUNNING' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, gen, next, runnerwire.MethodStart); err != nil {
		t.Fatal(err)
	}
	if err := st.RetryRunnerExitTail(ctx, rn.ID, run.ID, gen, tail); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("old receipt tore down new incarnation")
	}
	if ok, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest); err != nil || ok {
		t.Fatalf("old receipt replay %v %v", ok, err)
	}
	got, err = st.GetRun(ctx, run.ID)
	if err != nil || got.State != types.RunRunning {
		t.Fatalf("old exit finalized new generation %s %v", got.State, err)
	}
}

func TestPG_RunnerExitOwnershipStateAndReceiptIntegrity(t *testing.T) {
	for _, scenario := range []string{"wrong-owner", "revoked", "killed", "interactive-outage", "other-lost", "headless-outage"} {
		t.Run(scenario, func(t *testing.T) {
			pool, st, rn, run, _ := spoolPGFixture(t)
			ctx := context.Background()
			gen := uuid.New()
			ref := "runner:" + rn.ID.String() + "/agent"
			if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
				t.Fatal(err)
			}
			if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, gen, runnerwire.MethodExec); err != nil {
				t.Fatal(err)
			}
			if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, gen, "exec"); err != nil {
				t.Fatal(err)
			}
			query := ""
			switch scenario {
			case "wrong-owner":
				query = `UPDATE agent_runs SET created_by='other' WHERE id=$1`
			case "revoked":
				if _, err := pool.Exec(ctx, `UPDATE runners SET revoked_at=now(),state='revoked' WHERE id=$1`, rn.ID); err != nil {
					t.Fatal(err)
				}
			case "killed":
				query = `UPDATE agent_runs SET state='KILLED' WHERE id=$1`
			case "interactive-outage":
				query = `UPDATE agent_runs SET interactive=true,lost_at=now(),lost_reason='outage' WHERE id=$1`
			case "other-lost":
				query = `UPDATE agent_runs SET lost_at=now(),lost_reason='reboot' WHERE id=$1`
			case "headless-outage":
				query = `UPDATE agent_runs SET interactive=false,lost_at=now(),lost_reason='outage' WHERE id=$1`
			}
			if query != "" {
				if _, err := pool.Exec(ctx, query, run.ID); err != nil {
					t.Fatal(err)
				}
			}
			exit := runnerwire.AgentExit{Generation: gen, ExecID: "exec", Ref: ref, Code: 7, ObservedAt: time.Now()}
			accepted, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest)
			if scenario != "headless-outage" {
				if accepted || !errors.Is(err, store.ErrRunnerExecutionRefused) {
					t.Fatalf("forbidden exit %v %v", accepted, err)
				}
				return
			}
			if !accepted || err != nil {
				t.Fatalf("kept headless exit %v %v", accepted, err)
			}
			exit.Code = 0
			if _, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest); !errors.Is(err, store.ErrRunnerExecutionRefused) {
				t.Fatalf("receipt collision accepted: %v", err)
			}
		})
	}
}

func TestPG_RunnerExitStagesBeforeBindingWithoutLifecycleEffects(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	gen := uuid.New()
	ref := "runner:" + rn.ID.String() + "/agent"
	if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, gen, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	exit := runnerwire.AgentExit{Generation: gen, ExecID: "exec-early", Ref: ref, Code: 0, ObservedAt: time.Now()}
	if err := st.StageRunnerExit(ctx, rn.ID, run.ID, exit); err != nil {
		t.Fatal(err)
	}
	if err := st.StageRunnerExit(ctx, rn.ID, run.ID, exit); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil || got.State != types.RunRunning {
		t.Fatal("stage changed lifecycle", err)
	}
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1`, run.ID).Scan(&auditCount); err != nil || auditCount != 0 {
		t.Fatal("stage authored audit", err)
	}
	if rows, err := st.ListRunnerExitWork(ctx, uuid.Nil); err != nil || len(rows) != 0 {
		t.Fatal("unbound exit ready for finalization", err)
	}
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, gen, uuid.New(), runnerwire.MethodExec); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatal("pending candidate allowed new incarnation", err)
	}
	if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, gen, "exec-early"); err != nil {
		t.Fatal(err)
	}
	if rows, err := st.ListRunnerExitWork(ctx, uuid.Nil); err != nil || len(rows) != 1 {
		t.Fatalf("bound candidate lost: %d %v", len(rows), err)
	}
	if accepted, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest); err != nil || !accepted {
		t.Fatalf("bound candidate not accepted %v %v", accepted, err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	tailDone := make(chan error, 1)
	go func() {
		tailDone <- st.RetryRunnerExitTail(ctx, rn.ID, run.ID, gen, func(context.Context, types.AgentRun, runnerwire.AgentExit) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	staged := make(chan error, 1)
	go func() { staged <- st.StageRunnerExit(ctx, rn.ID, run.ID, exit) }()
	select {
	case err := <-staged:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("read-loop stage blocked behind tail operation lock")
	}
	close(release)
	if err := <-tailDone; err != nil {
		t.Fatal(err)
	}
}

// RetractRunnerExecution takes back only a generation that is the run's, unbound, and named by no exit receipt or
// runner action: it puts back the row the generation replaced, or removes the row it created. Anything else is left.
func TestPG_RunnerExecutionRetractTakesBackOnlyAnUnusedGeneration(t *testing.T) {
	_, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	ref := "runner:" + rn.ID.String() + "/agent"
	if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
		t.Fatal(err)
	}
	of := func(id uuid.UUID) store.RunnerExecution {
		t.Helper()
		cur, err := st.RunnerExecutionOf(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return cur
	}
	// A first generation over none is removed, and a new first one is issued after it.
	g1 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, g1, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, g1, store.RunnerExecution{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RunnerExecutionOf(ctx, run.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("execution after taking back the first generation: %v, want none", err)
	}
	g1 = uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, g1, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, g1, "exec-1"); err != nil {
		t.Fatal(err)
	}
	prior := of(run.ID)
	// A Start's generation over a bound one puts that one back; a generation that is not the run's changes nothing.
	g2 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, g1, g2, runnerwire.MethodStart); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, g2, prior); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, uuid.New(), prior); err != nil {
		t.Fatal(err)
	}
	if cur := of(run.ID); cur != prior {
		t.Fatalf("execution after the take-back = %+v, want %+v", cur, prior)
	}
	// An unbound prior is never put back.
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, g2, store.RunnerExecution{RunnerID: rn.ID, Generation: g1, Operation: runnerwire.MethodExec}); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("take-back to an unbound prior = %v, want refused", err)
	}
	// A bound generation is never taken back.
	g3 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, g1, g3, runnerwire.MethodStart); err != nil {
		t.Fatalf("the next Start after the take-back: %v", err)
	}
	if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, g3, "exec-3"); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, g3, prior); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("take-back of a bound generation = %v, want refused", err)
	}
	bound := of(run.ID)
	if bound.Generation != g3 || bound.ExecID != "exec-3" {
		t.Fatalf("execution after the refused take-back = %+v, want G3 bound", bound)
	}
	// An unbound generation an exit receipt names is never taken back.
	g4 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, g3, g4, runnerwire.MethodStart); err != nil {
		t.Fatal(err)
	}
	if err := st.StageRunnerExit(ctx, rn.ID, run.ID, runnerwire.AgentExit{Generation: g4, ExecID: "exec-4", Ref: ref, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, run.ID, g4, bound); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("take-back of a generation an exit names = %v, want refused", err)
	}
	if cur := of(run.ID); cur.Generation != g4 || cur.ExecID != "" {
		t.Fatalf("execution after the refused take-back = %+v, want G4 unbound", cur)
	}
	// An unbound generation a runner action names is never taken back.
	other := newRun(types.RunRunning)
	other.CreatedBy, other.Placement, other.RunnerID, other.EvidenceSource = rn.Owner, types.PlacementLocal, &rn.ID, types.RunEvidenceRunnerAsserted
	other, err := st.CreateRun(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	otherRef := "runner:" + rn.ID.String() + "/other"
	if err := st.SetSandboxRef(ctx, other.ID, otherRef); err != nil {
		t.Fatal(err)
	}
	g5 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, other.ID, uuid.Nil, g5, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.QueueRunnerTeardown(ctx, rn.ID, types.RunnerActionKill, otherRef); err != nil {
		t.Fatal(err)
	}
	if err := st.RetractRunnerExecution(ctx, rn.ID, other.ID, g5, store.RunnerExecution{}); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("take-back of a generation a runner action names = %v, want refused", err)
	}
	if cur := of(other.ID); cur.Generation != g5 || cur.ExecID != "" {
		t.Fatalf("execution after the refused take-back = %+v, want G5 unbound", cur)
	}
}

// RunnerExecutionAdmits answers as BeginRunnerExecution would for a new generation after previous, and writes
// nothing: each refusal here is Begin's too.
func TestPG_RunnerExecutionAdmitsAnswersAsBeginWould(t *testing.T) {
	_, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	ref := "runner:" + rn.ID.String() + "/agent"
	if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
		t.Fatal(err)
	}
	refused := func(runID, previous uuid.UUID, what string) {
		t.Helper()
		if _, err := st.RunnerExecutionAdmits(ctx, rn.ID, runID, previous); !errors.Is(err, store.ErrRunnerExecutionRefused) {
			t.Fatalf("admits %s = %v, want refused", what, err)
		}
		if _, err := st.BeginRunnerExecution(ctx, rn.ID, runID, previous, uuid.New(), runnerwire.MethodStart); !errors.Is(err, store.ErrRunnerExecutionRefused) {
			t.Fatalf("begin %s = %v, want refused as admits was", what, err)
		}
	}
	if cur, err := st.RunnerExecutionAdmits(ctx, rn.ID, run.ID, uuid.Nil); err != nil || cur != (store.RunnerExecution{}) {
		t.Fatalf("admits a first generation = %+v, %v; want none current, admitted", cur, err)
	}
	refused(run.ID, uuid.New(), "after a generation the run never had")
	g1 := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, g1, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	refused(run.ID, g1, "after an unbound generation")
	if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, g1, "exec-1"); err != nil {
		t.Fatal(err)
	}
	want, err := st.RunnerExecutionOf(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur, err := st.RunnerExecutionAdmits(ctx, rn.ID, run.ID, g1); err != nil || cur != want {
		t.Fatalf("admits after a bound generation = %+v, %v; want %+v, admitted", cur, err, want)
	}
	refused(run.ID, uuid.Nil, "after none while a generation is current")
	if err := st.StageRunnerExit(ctx, rn.ID, run.ID, runnerwire.AgentExit{Generation: g1, ExecID: "exec-1", Ref: ref, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	refused(run.ID, g1, "while an exit's tail is incomplete")
	if cur, err := st.RunnerExecutionOf(ctx, run.ID); err != nil || cur != want {
		t.Fatalf("execution after the answers = %+v, %v; want %+v unchanged", cur, err, want)
	}
	other := newRun(types.RunRunning)
	other.CreatedBy, other.Placement, other.RunnerID, other.EvidenceSource = rn.Owner, types.PlacementLocal, &rn.ID, types.RunEvidenceRunnerAsserted
	other, err = st.CreateRun(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	otherRef := "runner:" + rn.ID.String() + "/other"
	if err := st.SetSandboxRef(ctx, other.ID, otherRef); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.QueueRunnerTeardown(ctx, rn.ID, types.RunnerActionKill, otherRef); err != nil {
		t.Fatal(err)
	}
	refused(other.ID, uuid.Nil, "while a runner action is unsettled")
}

// An execution counts as never sent only on an inventory begun after it was issued. The dispatcher's own heartbeat may
// have failed since long before, so issuing the execution stamps the run's heartbeat: an inventory from before then,
// however long after that old heartbeat, says nothing of this execution, and a later one that lacks the run does.
func TestPG_RunnerExecutionUnsentNeedsAnInventoryBegunAfterIt(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	session := uuid.New()
	check := func(when string, wantUnsent, wantAsk bool) {
		t.Helper()
		want := uuid.Nil
		if wantAsk {
			want = session // the session whose inventory it read
		}
		if unsent, ask, err := st.RunnerExecutionUnsent(ctx, run.ID, 90*time.Second); err != nil || unsent != wantUnsent || ask != want {
			t.Errorf("%s: unsent %v, ask %v, %v; want %v, %v", when, unsent, ask, err, wantUnsent, want)
		}
	}
	exec(`UPDATE agent_runs SET watcher_heartbeat = now() - interval '1 hour' WHERE id = $1`, run.ID)
	exec(`INSERT INTO runner_inventories(runner_id, session_id, owner, complete, created_at)
		VALUES ($1, $2, $3, true, now() - interval '10 minutes')`, rn.ID, session, rn.Owner)
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, uuid.New(), runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	check("an inventory from before an execution just issued", false, false)
	exec(`UPDATE agent_runs SET watcher_heartbeat = watcher_heartbeat - interval '1 hour' WHERE id = $1`, run.ID)
	exec(`UPDATE runner_inventories SET created_at = now() - interval '2 hours' WHERE runner_id = $1`, rn.ID)
	check("an inventory from before the execution, its dispatcher long silent", false, true)
	exec(`UPDATE runner_inventories SET complete = false WHERE runner_id = $1`, rn.ID)
	check("an inventory still arriving", false, false)
	exec(`UPDATE runner_inventories SET complete = true, created_at = now() - interval '30 minutes' WHERE runner_id = $1`, rn.ID)
	check("an inventory begun half an hour after the execution", true, false)
	exec(`INSERT INTO runner_inventory_observations(runner_id, run_id, assertion) VALUES ($1, $2, '{}')`, rn.ID, run.ID)
	check("an inventory that holds the run", false, false)
}
