// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// counterfactual: the live completion watcher (startCompletionWatcher) and the
// boot reconciler (reconcileFinalize) are the two run-finalize paths, and both
// route through finalizeRunTail rather than each inlining the same terminal
// sequence to be hand-kept in sync. This test drives each path and
// asserts the identical terminal side effects: a success audit, exactly one
// revoke-cascade, and exactly one sandbox teardown. If either caller stops
// calling the shared tail (re-inlines and drops, e.g., the revoke or the
// teardown), the paths silently diverge and one of these assertions fails.

// syncAudit is a mutex-guarded audit recorder — the completion watcher records
// from its detached goroutine, so recRecorder's lockless append would race.
type syncAudit struct {
	mu     sync.Mutex
	events []types.AuditEvent
}

func (a *syncAudit) Record(_ context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	return nil
}

func (a *syncAudit) has(runID uuid.UUID, action, outcome string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.events {
		ev := &a.events[i]
		if ev.Action == action && ev.Outcome == outcome && ev.RunID != nil && *ev.RunID == runID {
			return true
		}
	}
	return false
}

// snapshot is a copy of every recorded event, read under the lock.
func (a *syncAudit) snapshot() []types.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]types.AuditEvent(nil), a.events...)
}

// eventsFor returns every recorded event for runID/action, in recorded
// order — used where a test needs to inspect an event's Data, not just
// whether one landed.
func (a *syncAudit) eventsFor(runID uuid.UUID, action string) []types.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []types.AuditEvent
	for _, ev := range a.events {
		if ev.Action == action && ev.RunID != nil && *ev.RunID == runID {
			out = append(out, ev)
		}
	}
	return out
}

// finalizeTailRunner exits cleanly (Wait → 0) so the completion watcher takes its
// inline finalize path, and counts sandbox teardowns.
type finalizeTailRunner struct {
	*fakeRunner
	mu    sync.Mutex
	stops int
}

func (r *finalizeTailRunner) Wait(context.Context, string) (int, error) { return 0, nil }

func (r *finalizeTailRunner) StopSandbox(context.Context, string) error {
	r.mu.Lock()
	r.stops++
	r.mu.Unlock()
	return nil
}

func (r *finalizeTailRunner) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

func newFinalizeTailServer(t *testing.T, st *dispatchTestStore, brk *raceBroker, rn runner.Runner, audit *syncAudit) *Server {
	t.Helper()
	h := newHarness(t)
	cfg := baseTestConfig(h, st)
	cfg.Runner = rn
	cfg.Broker = brk
	cfg.Audit = audit
	return testServer(t, cfg)
}

func newFinalizeRun() types.AgentRun {
	now := time.Now().UTC()
	return types.AgentRun{
		ID: uuid.New(), CreatedAt: now, UpdatedAt: now, CreatedBy: "t@example.com",
		Agent: "claude-code", ConfinementClass: types.CC1, State: types.RunRunning,
		RunnerTarget: "docker", Task: "do the thing",
	}
}

func TestFinalizeTail_CompletionWatcherAndReconcile_ShareTerminalSequence(t *testing.T) {
	// Path A — the live completion watcher on a clean agent exit (Wait → 0).
	runA := newFinalizeRun()
	stA := &dispatchTestStore{run: runA, state: types.RunRunning}
	brkA := &raceBroker{}
	rnA := &finalizeTailRunner{fakeRunner: &fakeRunner{}}
	auditA := &syncAudit{}
	srvA := newFinalizeTailServer(t, stA, brkA, rnA, auditA)

	srvA.startCompletionWatcher(runA.ID, "ref-a", "exec-a")

	// The watcher is detached: wait for the terminal state, the revoke and the teardown
	// (each fires after the one before it, so a poll that stops early reads the next as 0).
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) &&
		!(stA.State() == types.RunCompleted && brkA.revocations(runA.ID) > 0 && rnA.stopCount() > 0) {
		time.Sleep(10 * time.Millisecond)
	}

	if got := stA.State(); got != types.RunCompleted {
		t.Fatalf("watcher: a clean exit 0 must finalize COMPLETED, got %q", got)
	}
	if revs := brkA.revocations(runA.ID); revs != 1 {
		t.Errorf("watcher: the shared tail must revoke exactly once, got %d", revs)
	}
	if rnA.stopCount() != 1 {
		t.Errorf("watcher: the shared tail must tear the sandbox down once, got %d", rnA.stopCount())
	}
	if !auditA.has(runA.ID, "run.complete", "success") {
		t.Error("watcher: the shared tail must emit run.complete/success")
	}

	// Path B — the boot reconciler finalizing a stranded run. Same tail, distinct
	// audit context (run.reconcile) and CAS entry (reads current state first).
	runB := newFinalizeRun()
	stB := &dispatchTestStore{run: runB, state: types.RunRunning}
	brkB := &raceBroker{}
	rnB := &finalizeTailRunner{fakeRunner: &fakeRunner{}}
	auditB := &syncAudit{}
	srvB := newFinalizeTailServer(t, stB, brkB, rnB, auditB)

	srvB.reconcileFinalize(context.Background(), runB.ID, types.RunFailed, "ref-b", "reconciled")

	if got := stB.State(); got != types.RunFailed {
		t.Fatalf("reconcile: run must finalize FAILED, got %q", got)
	}
	if revs := brkB.revocations(runB.ID); revs != 1 {
		t.Errorf("reconcile: the shared tail must revoke exactly once, got %d", revs)
	}
	if rnB.stopCount() != 1 {
		t.Errorf("reconcile: the shared tail must tear the sandbox down once, got %d", rnB.stopCount())
	}
	if !auditB.has(runB.ID, "run.reconcile", "success") {
		t.Error("reconcile: the shared tail must emit run.reconcile/success")
	}
}

var _ runner.Runner = (*finalizeTailRunner)(nil)

// execNeverStartedRunner's Wait always fails wrapping runner.ErrExecNeverStarted
// — modeling the k8s driver having already proven the agent exec container
// will never reach a terminal state on its own (a hard Waiting reason).
type execNeverStartedRunner struct {
	*fakeRunner
	mu    sync.Mutex
	stops int
}

func (r *execNeverStartedRunner) Wait(context.Context, string) (int, error) {
	return 0, fmt.Errorf("k8s: exec wait: agent container never started (CreateContainerConfigError: secret not found): %w",
		runner.ErrExecNeverStarted)
}

func (r *execNeverStartedRunner) StopSandbox(context.Context, string) error {
	r.mu.Lock()
	r.stops++
	r.mu.Unlock()
	return nil
}

func (r *execNeverStartedRunner) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

// A kept run whose agent never started keeps its files: the watcher neither moves it nor stops its sandbox.
func TestStartCompletionWatcher_ExecNeverStartedLeavesAKeptRun(t *testing.T) {
	run := newFinalizeRun()
	lost := time.Now()
	run.LostAt = &lost
	st := &dispatchTestStore{run: run, state: types.RunRunning}
	rn := &execNeverStartedRunner{fakeRunner: &fakeRunner{}}
	srv := newFinalizeTailServer(t, st, &raceBroker{}, rn, &syncAudit{})
	srv.startCompletionWatcher(run.ID, "ref-never-started", "exec-1")
	time.Sleep(200 * time.Millisecond) // the watcher's goroutine reports to nobody
	if got := st.State(); got != types.RunRunning || rn.stopCount() != 0 {
		t.Errorf("state %q with %d sandbox stops, want RUNNING and none", got, rn.stopCount())
	}
}

// TestStartCompletionWatcher_ExecNeverStartedFailsRunDirectly: a Wait error
// wrapping runner.ErrExecNeverStarted is proof the
// agent exec will never reach a terminal state on its own — it must NOT be
// treated as a transient probe error and handed off to reconcileWatch (which
// would retry the identical dead end forever). The run must instead fail
// directly through the normal terminal tail: exactly one run.complete
// failure event, carrying exec_started:false, and the sandbox torn down.
func TestStartCompletionWatcher_ExecNeverStartedFailsRunDirectly(t *testing.T) {
	run := newFinalizeRun()
	st := &dispatchTestStore{run: run, state: types.RunRunning}
	brk := &raceBroker{}
	rn := &execNeverStartedRunner{fakeRunner: &fakeRunner{}}
	audit := &syncAudit{}
	srv := newFinalizeTailServer(t, st, brk, rn, audit)

	srv.startCompletionWatcher(run.ID, "ref-never-started", "exec-1")

	// The watcher's CAS to FAILED and its finalizeRunTail side effects (the
	// audit write, StopSandbox) are sequential in the SAME goroutine, but that
	// sequence keeps running after the CAS — so a poll that stops on state
	// alone can observe FAILED a step before the audit event or the
	// StopSandbox call it implies. Poll the joint condition instead: state,
	// audit and teardown must all have landed before any of them is asserted.
	failures, sawExecStartedFalse := 0, false
	ready := func() bool {
		failures, sawExecStartedFalse = 0, false
		for _, ev := range audit.eventsFor(run.ID, "run.complete") {
			if ev.Outcome != "failure" {
				continue
			}
			failures++
			var d struct {
				ExecStarted *bool `json:"exec_started"`
			}
			_ = json.Unmarshal(ev.Data, &d)
			if d.ExecStarted != nil && !*d.ExecStarted {
				sawExecStartedFalse = true
			}
		}
		return st.State() == types.RunFailed && rn.stopCount() == 1 && failures >= 1
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !ready() {
		time.Sleep(10 * time.Millisecond)
	}

	if got := st.State(); got != types.RunFailed {
		t.Fatalf("state = %q, want FAILED (exec-never-started is not a transient probe error)", got)
	}
	if rn.stopCount() != 1 {
		t.Errorf("StopSandbox calls = %d, want exactly 1 (finalized through the normal terminal tail)", rn.stopCount())
	}
	if failures != 1 {
		t.Errorf("run.complete failure events = %d, want exactly 1 (no duplicate audit)", failures)
	}
	if !sawExecStartedFalse {
		t.Error("no run.complete failure event carried exec_started:false")
	}
}
