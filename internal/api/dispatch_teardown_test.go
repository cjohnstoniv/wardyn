// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// This file pins the TEARDOWN-HONESTY invariant on dispatch's compensation
// sites, the one reconcile.go states verbatim for reconcileFinalize: a swallowed
// StopSandbox error leaves a live/routable container that the next boot SKIPS
// (the run is terminal by then ⇒ ReconcileOnBoot's isTerminalRunState guard
// drops it), abandoning it — and the proxy sidecar holding the resolved
// injection credential VALUES — forever with no record. reconcile_test.go
// asserts it for the reconciler; these assert it for the three dispatch sites,
// none of which may discard the error (`_ = s.cfg.Runner.StopSandbox(...)`) or,
// at the kill-race site, audit "sandbox torn down" whether or not that
// happened.

// dispatchTestStore is an in-memory Store with just the surface dispatch drives:
// one run, one atomic state cell. Deliberately NOT the PG harness — this
// invariant must be provable without WARDYN_TEST_PG.
type dispatchTestStore struct {
	unsupportedRunStore
	mu          sync.Mutex
	run         types.AgentRun
	state       types.RunState
	failureHint string
	site        types.SiteConfig        // what GetSiteConfig returns
	grants      []types.CredentialGrant // what ListGrantsByRun returns
	grantsErr   error                   // when set, ListGrantsByRun fails with it
	// dbNow is the fake database's clock: what now() answers for RunEndsOpen and the forced claim's hold-off,
	// and what DatabaseNow (store.DatabaseClock) answers. Nil is the real clock for those reads, and
	// DatabaseNow then answers zero, so the server's own clock (Config.Now) stands in. endsErr, when set, fails
	// RunEndsOpen; clockErr, when set, fails DatabaseNow.
	dbNow    func() time.Time
	endsErr  error
	clockErr error
}

// clockNow is the fake database's now() (dbNow), or the real clock. The caller may hold s.mu.
func (s *dispatchTestStore) clockNow() time.Time {
	if s.dbNow != nil {
		return s.dbNow()
	}
	return time.Now()
}

// DatabaseNow implements store.DatabaseClock over dbNow: clockErr, when set, fails the read; zero while dbNow is
// nil, so Server.dbNow falls back to the server's clock, as it does for a store without the read.
func (s *dispatchTestStore) DatabaseNow(context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clockErr != nil {
		return time.Time{}, s.clockErr
	}
	if s.dbNow == nil {
		return time.Time{}, nil
	}
	return s.dbNow(), nil
}

// RunEndsOpen implements store.RunEndsReader over the fixture's run, as the database does: the run's end
// and its end plus grace against the fake database's clock (dbNow), never the server's.
func (s *dispatchTestStore) RunEndsOpen(_ context.Context, _ uuid.UUID, grace time.Duration) (bool, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endsErr != nil {
		return false, false, s.endsErr
	}
	now := s.clockNow()
	end := s.run.EndsAt
	return end == nil || end.After(now), end == nil || end.Add(grace).After(now), nil
}

func (s *dispatchTestStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grants, s.grantsErr
}

func (s *dispatchTestStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.run
	r.State = s.state
	return r, nil
}

func (s *dispatchTestStore) UpdateRunStateIf(_ context.Context, _ uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != from {
		return false, nil
	}
	s.state = to
	return true, nil
}

func (s *dispatchTestStore) State() types.RunState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *dispatchTestStore) SetSandboxRef(context.Context, uuid.UUID, string) error { return nil }

// SetRunDiskMiB records onto run, so GetRun shows what dispatch persisted.
func (s *dispatchTestStore) SetRunDiskMiB(_ context.Context, _ uuid.UUID, mib int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.DiskMiB = mib
	return nil
}

// SetRunImage records onto run, so GetRun shows the image dispatch persisted.
func (s *dispatchTestStore) SetRunImage(_ context.Context, _ uuid.UUID, image string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.Image = image
	return nil
}
func (s *dispatchTestStore) SetRunImageAdmission(context.Context, uuid.UUID, *types.ImageAdmissionVerdict) error {
	return nil
}
func (s *dispatchTestStore) SetRunAgentExecID(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *dispatchTestStore) SetRunFailureHint(_ context.Context, _ uuid.UUID, hint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failureHint = hint
	return nil
}
func (s *dispatchTestStore) FailureHint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failureHint
}
func (s *dispatchTestStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return s.site, nil
}

// killRaceRunner models the kill-race: the STARTING->RUNNING CAS will lose (the
// store cell has already moved on), and the compensating teardown FAILS — the
// exact shape that abandons a live sandbox. onCreate runs inside CreateSandbox,
// the window a real kill lands in (an image pull takes minutes).
type killRaceRunner struct {
	*fakeRunner
	mu       sync.Mutex
	stopErr  error
	stops    int
	onCreate func()
}

func (r *killRaceRunner) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	if r.onCreate != nil {
		r.onCreate()
	}
	return r.fakeRunner.CreateSandbox(ctx, spec)
}

func (r *killRaceRunner) StopSandbox(context.Context, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops++
	return r.stopErr
}

func (r *killRaceRunner) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

// execFailRunner fails the agent Exec (dispatch's other compensation site) and
// fails the teardown that follows.
type execFailRunner struct {
	*killRaceRunner
	execErr error
}

func (r *execFailRunner) Exec(context.Context, string, []string) (string, error) {
	return "", r.execErr
}

// dispatchTeardownFixture wires a Server whose store's state cell starts at
// `start` and whose runner is `rn`, then returns the run dispatch will drive.
func dispatchTeardownFixture(t *testing.T, rn runner.Runner, start types.RunState) (*Server, *dispatchTestStore, *recRecorder, types.AgentRun) {
	t.Helper()
	h := newHarness(t)
	runID := uuid.New()
	now := time.Now().UTC()
	run := types.AgentRun{
		ID: runID, CreatedAt: now, UpdatedAt: now, CreatedBy: "t@example.com",
		Agent: "claude-code", ConfinementClass: types.CC1, State: types.RunPending,
		RunnerTarget: "docker", Task: "do the thing",
	}
	st := &dispatchTestStore{run: run, state: start}
	audit := &recRecorder{}
	cfg := baseTestConfig(h, st)
	cfg.Runner = rn
	cfg.Broker = h.broker
	cfg.Audit = audit
	return New(cfg), st, audit, run
}

// findAudit returns the last event matching action+outcome for runID.
func findAudit(events []types.AuditEvent, runID uuid.UUID, action, outcome string) *types.AuditEvent {
	var hit *types.AuditEvent
	for i := range events {
		ev := &events[i]
		if ev.Action == action && ev.Outcome == outcome && ev.RunID != nil && *ev.RunID == runID {
			hit = ev
		}
	}
	return hit
}

// findTeardownError returns the run's event carrying a teardown_error, if any.
// The teardown outcome is its own fact, audited under the phase's action
// (run.dispatch / run.selftest / run.exec) — it is NOT necessarily the same
// event as the phase's own failure report.
func findTeardownError(events []types.AuditEvent, runID uuid.UUID) *types.AuditEvent {
	for i := range events {
		ev := &events[i]
		if ev.RunID != nil && *ev.RunID == runID && strings.Contains(string(ev.Data), "teardown_error") {
			return ev
		}
	}
	return nil
}

// TestDispatch_KillRaceTeardownFailure_AuditsTeardownError is the counterfactual
// for dispatch's kill-race compensation site: a kill wins the run mid-
// CreateSandbox, so dispatch tears the sandbox it just created back down — and
// when THAT fails, the orphan must be recorded. The run is KILLED (terminal) by
// then, so ReconcileOnBoot will never revisit it: this audit event is the only
// record that a live container + proxy holding injected credentials still exists.
// Counterfactual: with `_ = s.cfg.Runner.StopSandbox(...)` the error is
// discarded and no failure event carries teardown_error.
func TestDispatch_KillRaceTeardownFailure_AuditsTeardownError(t *testing.T) {
	rn := &killRaceRunner{fakeRunner: &fakeRunner{}, stopErr: errors.New("docker: daemon unreachable")}
	// Start PENDING so dispatch's entry claim wins, then flip the cell to KILLED
	// behind its back via the runner's CreateSandbox — modelling the kill that
	// lands while the image pulls.
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
	rn.onCreate = func() {
		st.mu.Lock()
		st.state = types.RunKilled
		st.mu.Unlock()
	}

	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "wardyn/claude-code:latest",
		Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})

	if rn.stopCount() != 1 {
		t.Fatalf("dispatch must tear the orphaned sandbox down exactly once, got %d stops", rn.stopCount())
	}
	if got := st.State(); got != types.RunKilled {
		t.Fatalf("dispatch must not resurrect the killed run; state = %q, want KILLED", got)
	}
	if findAudit(audit.events, run.ID, "run.dispatch", "failure") == nil {
		t.Fatal("no run.dispatch/failure event for the aborted dispatch")
	}
	ev := findTeardownError(audit.events, run.ID)
	if ev == nil {
		t.Fatalf("a failed compensating teardown must be audited with teardown_error — the run is terminal, so no future boot reconciles this live sandbox; events=%s", auditDump(audit.events, run.ID))
	}
	if ev.Action != "run.dispatch" || ev.Outcome != "failure" {
		t.Errorf("teardown_error must be audited under the phase's action as a failure, got %s/%s", ev.Action, ev.Outcome)
	}
	if !strings.Contains(string(ev.Data), `"teardown_error":"`+auditStepStopSandbox+`"`) || strings.Contains(string(ev.Data), "daemon unreachable") {
		t.Errorf("the teardown_error must name the step, never the error's text, got %s", ev.Data)
	}
	// HONESTY: never assert a containment step that was not observed.
	for i := range audit.events {
		ev := &audit.events[i]
		if ev.RunID != nil && *ev.RunID == run.ID && strings.Contains(string(ev.Data), "sandbox torn down") {
			t.Errorf("audit asserts %q while the teardown actually FAILED: %s", "sandbox torn down", ev.Data)
		}
	}
}

// TestDispatch_ExecFailureTeardownFailure_AuditsTeardownError is the same
// counterfactual at dispatch's exec-failure site: the run.exec/failure event
// must carry the teardown error as well as the Exec error, or a sandbox
// orphaned on this path vanishes from the system of record.
func TestDispatch_ExecFailureTeardownFailure_AuditsTeardownError(t *testing.T) {
	rn := &execFailRunner{
		killRaceRunner: &killRaceRunner{fakeRunner: &fakeRunner{}, stopErr: errors.New("docker: no such container")},
		execErr:        errors.New("docker: exec create: OCI runtime error"),
	}
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)

	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "wardyn/claude-code:latest",
		Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})

	if rn.stopCount() != 1 {
		t.Fatalf("a failed Exec must tear the sandbox down exactly once, got %d stops", rn.stopCount())
	}
	if got := st.State(); got != types.RunFailed {
		t.Fatalf("a failed Exec must land the run FAILED, got %q", got)
	}
	// The Exec error and the teardown error are different facts; both must survive.
	if ev := findAudit(audit.events, run.ID, "run.exec", "failure"); ev == nil {
		t.Fatal("no run.exec/failure event emitted")
	}
	// The teardown row shares the action and outcome; the Exec failure is the one with an error. That row
	// names the step, never the runner's text.
	stamped := false
	for _, e := range audit.events {
		if e.Action == "run.exec" && e.Outcome == "failure" && strings.Contains(string(e.Data), `"reason":"agent_start"`) &&
			strings.Contains(string(e.Data), `"error":"`+auditStepStartAgentExec+`"`) &&
			!strings.Contains(string(e.Data), "OCI runtime error") {
			stamped = true
		}
	}
	if !stamped {
		t.Errorf("the Exec failure row must carry reason agent_start and the step, not the runner's text, got %s", auditDump(audit.events, run.ID))
	}
	if got := st.FailureHint(); got != agentStartUnknownHint {
		t.Errorf("the failure hint = %q, want the fixed sentence %q and none of the runner's text", got, agentStartUnknownHint)
	}
	ev := findTeardownError(audit.events, run.ID)
	if ev == nil {
		t.Fatalf("a failed teardown on the exec-failure path must be audited with teardown_error; the run is FAILED (terminal) so no boot reconciles the live sandbox — events=%s", auditDump(audit.events, run.ID))
	}
	if !strings.Contains(string(ev.Data), `"teardown_error":"`+auditStepStopSandbox+`"`) || strings.Contains(string(ev.Data), "no such container") {
		t.Errorf("the teardown_error must name the step, never the error's text, got %s", ev.Data)
	}
}

// waitTransientRunner models the docker blip that motivates the Wait-error
// handoff: Runner.Wait errors out (Driver.Wait gives up on the FIRST ExecInspect
// error), while the agent itself has really exited — which only an AgentStatus
// probe can see. The container is still up, so nothing else would ever tear it
// down.
type waitTransientRunner struct {
	*killRaceRunner
	waitErr   error
	agentExit int
}

func (r *waitTransientRunner) Wait(context.Context, string) (int, error) { return 0, r.waitErr }

func (r *waitTransientRunner) AgentStatus(_ context.Context, _, execID string) (runner.Status, error) {
	if execID == "" {
		return runner.Status{State: types.RunRunning}, nil
	}
	code := r.agentExit
	return runner.Status{State: types.RunStopped, ExitCode: &code}, nil
}

// TestCompletionWatcher_TransientWaitError_FinalizesViaHandoff pins the
// primary watcher — the one that runs for 100% of normal
// dispatches, unlike reconcileWatch which only runs after a daemon restart. A
// Wait error that is NOT the daemon shutting down is a probe failure, not "the
// run finished": this is the run's only watcher (one per dispatch, never
// respawned), so returning silently strands a RUNNING run with a live sandbox
// and un-revoked credentials, and the idle reaper is disabled on 6 of the 7
// shipped policies. The watcher hands off to reconcileWatch, which tolerates
// bounded probe errors and then finalizes + revokes + tears down.
// Counterfactual: with a bare `return` on werr != nil the run stays RUNNING,
// the broker never revokes, and the sandbox is never stopped.
func TestCompletionWatcher_TransientWaitError_FinalizesViaHandoff(t *testing.T) {
	prev := reconcileWatchIntervalNS.Swap(int64(20 * time.Millisecond))
	t.Cleanup(func() { reconcileWatchIntervalNS.Store(prev) })
	rn := &waitTransientRunner{
		killRaceRunner: &killRaceRunner{fakeRunner: &fakeRunner{}},
		waitErr:        errors.New("docker: wait: exec inspect: EOF"),
		agentExit:      0,
	}
	h := newHarness(t)
	runID := uuid.New()
	now := time.Now().UTC()
	run := types.AgentRun{
		ID: runID, CreatedAt: now, UpdatedAt: now, CreatedBy: "t@example.com",
		Agent: "claude-code", ConfinementClass: types.CC1, State: types.RunPending,
		RunnerTarget: "docker", Task: "do the thing",
	}
	st := &dispatchTestStore{run: run, state: types.RunPending}
	brk := &raceBroker{}
	cfg := baseTestConfig(h, st)
	cfg.Runner = rn
	cfg.Broker = brk
	cfg.Audit = &raceAudit{} // the watcher audits from its goroutine
	// A LIVE base ctx: this is the daemon running normally, NOT shutting down —
	// the discriminator the handoff keys off.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	cfg.BaseCtx = baseCtx
	srv := New(cfg)

	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "wardyn/claude-code:latest",
		Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})

	// The watcher is detached; reconcileWatch probes on its tick (5s, shrunk
	// above). Wait for the
	// WHOLE finalize, not just the state flip: the cascade wins the terminal CAS
	// FIRST and revokes after (deliberately — C002), so a poll that stops at
	// "terminal" can observe the run finalized microseconds before its revoke
	// lands and read revocations=0. The sandbox teardown comes after the revoke
	// (finalizeRunTailOrdered: revoke, output finalise, then StopSandbox), so the
	// stop is awaited as well. Wait for all three, then assert exactly-once.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) &&
		!(isTerminalRunState(st.State()) && brk.revocations(runID) > 0 && rn.stopCount() > 0) {
		time.Sleep(20 * time.Millisecond)
	}

	if got := st.State(); got != types.RunCompleted {
		t.Fatalf("a transient Wait error must NOT abandon the run: the agent exited 0, so it must finalize COMPLETED via the AgentStatus handoff; state = %q", got)
	}
	if revs := brk.revocations(runID); revs != 1 {
		t.Errorf("the finalized run's credentials must be revoked exactly once (cascade-on-every-stop); got %d", revs)
	}
	if rn.stopCount() == 0 {
		t.Error("finalize must tear the still-up sandbox down — nothing else ever will (the run is terminal, so no boot reconciles it)")
	}
}

// auditDump renders a run's events for a failure message.
func auditDump(events []types.AuditEvent, runID uuid.UUID) string {
	var b strings.Builder
	for i := range events {
		ev := &events[i]
		if ev.RunID != nil && *ev.RunID == runID {
			b.WriteString(ev.Action + "/" + ev.Outcome + " " + string(ev.Data) + "; ")
		}
	}
	return b.String()
}

var (
	_ runner.Runner = (*killRaceRunner)(nil)
	_ runner.Runner = (*execFailRunner)(nil)
	_ runner.Runner = (*waitTransientRunner)(nil)
)

// TestReconcileWatchInterval_ProductionValueUnchanged pins the tick the test
// above shrinks.
func TestReconcileWatchInterval_ProductionValueUnchanged(t *testing.T) {
	if got := time.Duration(reconcileWatchIntervalNS.Load()); got != 5*time.Second {
		t.Fatalf("reconcileWatch interval = %v, want the production 5s", got)
	}
}

// An Exec that succeeds but whose execution cannot be bound leaves a started agent the control plane cannot
// track: the run fails with the track hint and audit reason, never the start-failed ones, and the sandbox is
// stopped. The bind's error text reaches neither the hint nor the row.
func TestStartAgents_BindFailureAnswersTheTrackHint(t *testing.T) {
	rn := &killRaceRunner{fakeRunner: &fakeRunner{}}
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunRunning)
	// A generation with a store that is not the PG store: the bind is refused after the Exec succeeded.
	execution := runnerExecution{runnerID: uuid.New(), runID: run.ID, generation: uuid.New(), operation: "Exec"}

	srv.startAgentsOrIdle(context.Background(), run, nil, "ref-1", "wardyn/claude-code:latest", false, execution, nil, nil)

	if got := st.State(); got != types.RunFailed {
		t.Fatalf("run state = %q, want FAILED", got)
	}
	if got := st.FailureHint(); got != agentTrackFailedHint {
		t.Errorf("failure hint = %q, want %q", got, agentTrackFailedHint)
	}
	if rn.stopCount() != 1 {
		t.Errorf("stops = %d, want the sandbox stopped once", rn.stopCount())
	}
	ev := findAudit(audit.snapshot(), run.ID, "run.exec", "failure")
	if ev == nil || !strings.Contains(string(ev.Data), `"reason":"agent_track"`) ||
		strings.Contains(string(ev.Data), store.ErrRunnerExecutionRefused.Error()) {
		t.Errorf("run.exec failure row = %v, want reason agent_track without the error's text", ev)
	}
}
