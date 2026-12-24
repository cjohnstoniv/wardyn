// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// strandGateRunner answers every status and agent probe with st (or err), counts the probes, runs onProbe with each
// probe's number before it reads its answer, and records every sandbox stop, failing each with stopErr.
type strandGateRunner struct {
	*fakeRunner
	mu      sync.Mutex
	st      runner.Status
	err     error
	probes  int
	onProbe func(n int)
	stopErr error
	stops   []string
}

func (r *strandGateRunner) answer() (runner.Status, error) {
	r.mu.Lock()
	r.probes++
	n, hook := r.probes, r.onProbe
	r.mu.Unlock()
	if hook != nil {
		hook(n) // it may change this probe's answer
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st, r.err
}

func (r *strandGateRunner) Status(context.Context, string) (runner.Status, error) { return r.answer() }

func (r *strandGateRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return r.answer()
}

func (r *strandGateRunner) StopSandbox(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops = append(r.stops, ref)
	return r.stopErr
}

func (r *strandGateRunner) seen() (probes int, stops []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.probes, slices.Clone(r.stops)
}

func (r *strandGateRunner) set(f func(r *strandGateRunner)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

// strandGateProxyRunner is strandGateRunner that can also stop a proxy alone, for a sandbox kept for its folder.
type strandGateProxyRunner struct {
	*strandGateRunner
	proxied []string
}

func (r *strandGateProxyRunner) StopProxy(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proxied = append(r.proxied, ref)
	return nil
}

// strandGateStore holds one run's row as the store does: the watcher claim answers the row as it stands (once, until
// claimable is set again), and every state write is a compare-and-set. readErr fails the next read once; beforeCAS
// runs once, before the stranded end's write is judged, so a test can land another writer's move first.
type strandGateStore struct {
	unsupportedRunStore
	mu          sync.Mutex
	run         types.AgentRun
	claimable   bool
	reads       int
	readErr     error
	beforeCAS   func()
	cas         int
	hint        string
	beats       int
	everRunning bool
}

// strandGateSeen is what a strandGateStore saw.
type strandGateSeen struct {
	run         types.AgentRun
	reads, cas  int
	beats       int
	hint        string
	everRunning bool
}

func (s *strandGateStore) seen() strandGateSeen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strandGateSeen{run: s.run, reads: s.reads, cas: s.cas, beats: s.beats, hint: s.hint, everRunning: s.everRunning}
}

func (s *strandGateStore) set(f func(s *strandGateStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *strandGateStore) ListRuns(context.Context) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []types.AgentRun{s.run}, nil
}

func (s *strandGateStore) ClaimStaleRunWatchers(context.Context, string, time.Duration, []uuid.UUID) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.claimable || s.run.SandboxRef == "" || isTerminalRunState(s.run.State) {
		return nil, nil
	}
	s.claimable = false
	return []types.AgentRun{s.run}, nil
}

func (s *strandGateStore) HeartbeatRunWatcher(context.Context, uuid.UUID, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beats++
	return nil
}

func (s *strandGateStore) RunWatcherFresh(context.Context, uuid.UUID, time.Duration) (bool, error) {
	return false, nil
}

func (s *strandGateStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if err := s.readErr; err != nil {
		s.readErr = nil
		return types.AgentRun{}, err
	}
	if id != s.run.ID {
		return types.AgentRun{}, store.ErrNotFound
	}
	return s.run, nil
}

func (s *strandGateStore) SetSandboxRef(_ context.Context, _ uuid.UUID, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.SandboxRef = ref
	return nil
}

func (s *strandGateStore) SetRunDiskMiB(context.Context, uuid.UUID, int) error { return nil }

func (s *strandGateStore) SetRunAgentExecID(_ context.Context, _ uuid.UUID, execID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.AgentExecID = execID
	return nil
}

// move is the compare-and-set of every state write; the caller holds s.mu.
func (s *strandGateStore) move(from, to types.RunState) bool {
	if s.run.State != from {
		return false
	}
	s.run.State = to
	s.everRunning = s.everRunning || to == types.RunRunning
	return true
}

func (s *strandGateStore) UpdateRunStateIf(_ context.Context, _ uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.move(from, to), nil
}

func (s *strandGateStore) UpdateRunStateIfStranded(_ context.Context, _ uuid.UUID, from, to types.RunState, ref, execID string, _ bool, _ time.Duration) (bool, error) {
	s.mu.Lock()
	s.cas++
	hook := s.beforeCAS
	s.beforeCAS = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.SandboxRef != ref || s.run.AgentExecID != execID {
		return false, nil
	}
	return s.move(from, to), nil
}

func (s *strandGateStore) SetRunFailureHint(_ context.Context, _ uuid.UUID, hint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hint = hint
	return nil
}

// strandGateRun is a run left STARTING by a dispatcher that is gone, its agent pod created held: a task run unless
// interactive (an interactive run has no exec id either), on the server, or on a runner when where is "own" (a
// person's own runner) or "pool" (an organisation pool's).
func strandGateRun(interactive bool, where string) types.AgentRun {
	id := uuid.New()
	now := time.Now().UTC()
	run := types.AgentRun{
		ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: "t@example.com",
		Agent: "claude-code", ConfinementClass: types.CC1, State: types.RunStarting,
		RunnerTarget: "k8s", Placement: types.PlacementRemote, SandboxRef: "wardyn-agent-" + id.String(),
	}
	if interactive {
		run.Interactive = true
	} else {
		run.Task = "do the work"
	}
	if where == "own" || where == "pool" {
		rid := uuid.New()
		run.RunnerID, run.SandboxRef = &rid, placement.RunnerRefPrefix(rid.String())+"sbx-"+id.String()
		if where == "own" {
			run.Placement = types.PlacementLocal
		}
	}
	return run
}

// strandGateFixture is a server over one run, its runner answering st to every probe.
func strandGateFixture(t *testing.T, run types.AgentRun, st runner.Status) (*Server, *strandGateRunner, *strandGateStore, *harness) {
	t.Helper()
	h := newHarness(t)
	rn := &strandGateRunner{fakeRunner: &fakeRunner{}, st: st}
	fake := &strandGateStore{run: run, claimable: true}
	cfg := baseTestConfig(h, fake)
	cfg.Runner = rn
	cfg.Broker = h.broker
	return testServer(t, cfg), rn, fake, h
}

// strandGateDispatcherCAS is the dispatcher's own move to RUNNING after a release (runs_dispatch.go): from STARTING,
// and on a loss it stops the sandbox it created and goes no further.
func strandGateDispatcherCAS(srv *Server, run types.AgentRun) bool {
	ctx := context.Background()
	applied, err := srv.casRunState(ctx, run.ID, types.RunStarting, types.RunRunning)
	if err != nil || !applied {
		srv.stopSandboxOrAudit(ctx, run.ID, run.SandboxRef, "run.dispatch")
		return false
	}
	return true
}

func strandGateRevoked(h *harness, id uuid.UUID) bool {
	h.broker.mu.Lock()
	defer h.broker.mu.Unlock()
	return slices.Contains(h.broker.revoked, id)
}

// strandGateRows counts run id's audit rows of action and outcome whose data holds frag.
func strandGateRows(h *harness, id uuid.UUID, action, outcome, frag string) int {
	n := 0
	for _, ev := range runRows(h.audit.snapshot(), id) {
		if ev.Action == action && ev.Outcome == outcome && strings.Contains(string(ev.Data), frag) {
			n++
		}
	}
	return n
}

// strandGateSweep runs one watcher sweep and checks no watcher was attached: a watcher stamps its lease at once.
func strandGateSweep(t *testing.T, srv *Server, fake *strandGateStore) {
	t.Helper()
	if err := srv.sweepRunWatchers(context.Background()); err != nil {
		t.Fatalf("sweepRunWatchers: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if b := fake.seen().beats; b != 0 {
		t.Fatalf("%d lease stamps: a watcher was attached to a held start", b)
	}
}

// strandGateEnded checks the run was ended by the held-start rule: FAILED from STARTING through the one guarded
// write, its hint and run.reconcile row written with the reason for the gate state the runner answers, its
// credentials revoked and its sandbox stopped once.
func strandGateEnded(t *testing.T, h *harness, rn *strandGateRunner, fake *strandGateStore, run types.AgentRun) {
	t.Helper()
	seen := fake.seen()
	if seen.run.State != types.RunFailed || seen.cas != 1 || seen.everRunning {
		t.Fatalf("state %s after %d guarded writes (ever RUNNING %v), want FAILED from STARTING by one", seen.run.State, seen.cas, seen.everRunning)
	}
	rn.mu.Lock()
	reason := gatedStartInterrupted(rn.st.GateState)
	rn.mu.Unlock()
	if seen.hint != reason {
		t.Errorf("hint %q, want %q", seen.hint, reason)
	}
	if n := strandGateRows(h, run.ID, "run.reconcile", "success", reason); n != 1 {
		t.Errorf("%d run.reconcile rows naming the interrupted start, want 1", n)
	}
	if !strandGateRevoked(h, run.ID) {
		t.Error("the run's credentials were not revoked")
	}
	if _, stops := rn.seen(); len(stops) != 1 || stops[0] != run.SandboxRef {
		t.Errorf("StopSandbox %v, want [%s] once", stops, run.SandboxRef)
	}
}

// TestGatedStrand_P8ValueList pins the sweep rule's predicate row by row: the claim read, the probe and its gate
// state, then under tryHoldRunEnd the locked read (state, ref, exec id) and the CAS from STARTING to that snapshot.
func TestGatedStrand_P8ValueList(t *testing.T) {
	held := runner.Status{State: types.RunStarting, GateState: "held"}
	cases := []struct {
		name      string
		claim     func(r *types.AgentRun) // the row as the claim read it
		row       func(r *types.AgentRun) // the row as the locked read finds it
		st        runner.Status
		probeErr  error
		readErr   error
		hold      func(t *testing.T, srv *Server, id uuid.UUID) func()
		beforeCAS func(fake *strandGateStore)
		applied   bool
		probes    int
		reads     int // -1: not checked (the tail reads too)
		cas       int
		ended     bool
		state     types.RunState
	}{
		{name: "claim read not STARTING", claim: func(r *types.AgentRun) { r.State = types.RunRunning }, st: held, state: types.RunStarting},
		{name: "claim read ref empty", claim: func(r *types.AgentRun) { r.SandboxRef = "" }, st: held, state: types.RunStarting},
		{name: "probe error", probeErr: errors.New("injected probe failure"), probes: 1, state: types.RunStarting},
		{name: "probe runner offline", probeErr: fmt.Errorf("%w: no session", runner.ErrRunnerOffline), probes: 1, state: types.RunStarting},
		{name: "no gate state", st: runner.Status{State: types.RunStarting}, probes: 1, state: types.RunStarting},
		{name: "lock busy", st: held, applied: true, probes: 1, state: types.RunStarting,
			hold: func(t *testing.T, srv *Server, id uuid.UUID) func() {
				_, unlock, ok := srv.tryLockRunOp(context.Background(), id)
				if !ok {
					t.Fatal("take the run's lock")
				}
				return unlock
			}},
		{name: "no end-hold slot", st: held, applied: true, probes: 1, state: types.RunStarting,
			hold: func(t *testing.T, srv *Server, _ uuid.UUID) func() {
				for range maxEndHolds {
					if !srv.endHolds.take() {
						t.Fatal("take an end-hold slot")
					}
				}
				return func() {
					for range maxEndHolds {
						srv.endHolds.release()
					}
				}
			}},
		{name: "locked read error", st: held, readErr: errors.New("injected read failure"), applied: true, probes: 1, reads: 1, state: types.RunStarting},
		{name: "locked read RUNNING", row: func(r *types.AgentRun) { r.State = types.RunRunning }, st: held, applied: true, probes: 1, reads: 1, state: types.RunRunning},
		{name: "locked read KILLED", row: func(r *types.AgentRun) { r.State = types.RunKilled }, st: held, applied: true, probes: 1, reads: 1, state: types.RunKilled},
		{name: "locked read FAILED", row: func(r *types.AgentRun) { r.State = types.RunFailed }, st: held, applied: true, probes: 1, reads: 1, state: types.RunFailed},
		{name: "locked read STOPPED", row: func(r *types.AgentRun) { r.State = types.RunStopped }, st: held, applied: true, probes: 1, reads: 1, state: types.RunStopped},
		{name: "ref changed", row: func(r *types.AgentRun) { r.SandboxRef = "wardyn-agent-other" }, st: held, applied: true, probes: 1, reads: 1, state: types.RunStarting},
		{name: "exec id changed", row: func(r *types.AgentRun) { r.AgentExecID = "exec-2" }, st: held, applied: true, probes: 1, reads: 1, state: types.RunStarting},
		{name: "CAS lost", st: held, applied: true, probes: 1, reads: 1, cas: 1, state: types.RunRunning,
			beforeCAS: func(fake *strandGateStore) {
				fake.set(func(s *strandGateStore) { s.move(types.RunStarting, types.RunRunning) })
			}},
		{name: "all hold", st: held, applied: true, probes: 1, reads: -1, cas: 1, ended: true, state: types.RunFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := strandGateRun(false, "")
			srv, rn, fake, h := strandGateFixture(t, run, tc.st)
			rn.set(func(r *strandGateRunner) { r.err = tc.probeErr })
			claim := run
			if tc.claim != nil {
				tc.claim(&claim)
			}
			fake.set(func(s *strandGateStore) {
				if tc.row != nil {
					tc.row(&s.run)
				}
				s.readErr = tc.readErr
				if tc.beforeCAS != nil {
					s.beforeCAS = func() { tc.beforeCAS(fake) }
				}
			})
			if tc.hold != nil {
				release := tc.hold(t, srv, run.ID)
				defer release()
			}
			finalized := 0
			if got := srv.endInterruptedGatedStart(context.Background(), claim, &finalized); got != tc.applied {
				t.Fatalf("applied = %v, want %v", got, tc.applied)
			}
			seen := fake.seen()
			probes, stops := rn.seen()
			if probes != tc.probes || seen.cas != tc.cas || seen.run.State != tc.state {
				t.Fatalf("probes %d, guarded writes %d, state %s; want %d, %d, %s", probes, seen.cas, seen.run.State, tc.probes, tc.cas, tc.state)
			}
			if tc.reads >= 0 && seen.reads != tc.reads {
				t.Errorf("reads %d, want %d", seen.reads, tc.reads)
			}
			if tc.ended {
				if finalized != 1 {
					t.Errorf("finalized %d, want 1", finalized)
				}
				strandGateEnded(t, h, rn, fake, run)
				return
			}
			if finalized != 0 || len(stops) != 0 || seen.hint != "" || strandGateRevoked(h, run.ID) {
				t.Errorf("finalized %d, stops %v, hint %q, revoked %v; want no action", finalized, stops, seen.hint, strandGateRevoked(h, run.ID))
			}
		})
	}
}

// TestGatedStrand_S11aTaskRunDispatcherLost: a server task run whose dispatcher was lost during the hold (no exec
// id, which the strand guard would otherwise take) ends FAILED from STARTING, torn down once, with no watcher.
func TestGatedStrand_S11aTaskRunDispatcherLost(t *testing.T) {
	run := strandGateRun(false, "")
	srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
	strandGateSweep(t, srv, fake)
	strandGateEnded(t, h, rn, fake, run)
}

// TestGatedStrand_S11bInteractiveRunDispatcherLost: an interactive server run (same ref, empty exec id) whose
// dispatcher was lost during the hold, and again after the patch before its RUNNING write (the pod released and
// running), ends FAILED, torn down, with no watcher left.
func TestGatedStrand_S11bInteractiveRunDispatcherLost(t *testing.T) {
	for _, st := range []runner.Status{
		{State: types.RunStarting, GateState: "held"},
		{State: types.RunRunning, GateState: "released"},
	} {
		t.Run(st.GateState, func(t *testing.T) {
			run := strandGateRun(true, "")
			srv, rn, fake, h := strandGateFixture(t, run, st)
			strandGateSweep(t, srv, fake)
			strandGateEnded(t, h, rn, fake, run)
		})
	}
}

// TestGatedStrand_ReasonFollowsGateState: the run.reconcile row and the hint say the sandbox was held only when
// the probe read it held; a released pod's reason says it was released, and no other state claims either.
func TestGatedStrand_ReasonFollowsGateState(t *testing.T) {
	for _, gate := range []string{"held", "released", "unexpected"} {
		t.Run(gate, func(t *testing.T) {
			run := strandGateRun(false, "")
			srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: gate})
			strandGateSweep(t, srv, fake)
			strandGateEnded(t, h, rn, fake, run)
			held := strandGateRows(h, run.ID, "run.reconcile", "success", "while its sandbox was held")
			released := strandGateRows(h, run.ID, "run.reconcile", "success", "was released from the policy readback hold")
			if (held == 1) != (gate == "held") || (released == 1) != (gate == "released") {
				t.Errorf("rows saying held %d, released %d, for a probe that read %q", held, released, gate)
			}
		})
	}
}

// TestGatedStrand_S11cRunnerRuns: runner runs whose dispatcher was lost after the patch, swept on the replica holding
// the runner's session: a person's own-runner run (task and interactive) and an organisation pool run each end FAILED
// from STARTING, stopped once through the runner, no watcher. A task run whose runner is offline here fails the probe,
// so the strand guard runs unchanged: it leaves a run its runner holds to the runner.
func TestGatedStrand_S11cRunnerRuns(t *testing.T) {
	released := runner.Status{State: types.RunRunning, GateState: "released"}
	for _, tc := range []struct {
		name        string
		interactive bool
		where       string
	}{
		{"own runner task", false, "own"},
		{"own runner interactive", true, "own"},
		{"organisation pool task", false, "pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := strandGateRun(tc.interactive, tc.where)
			srv, rn, fake, h := strandGateFixture(t, run, released)
			strandGateSweep(t, srv, fake)
			strandGateEnded(t, h, rn, fake, run)
		})
	}
	t.Run("runner offline here", func(t *testing.T) {
		run := strandGateRun(false, "own")
		srv, rn, fake, h := strandGateFixture(t, run, runner.Status{})
		rn.set(func(r *strandGateRunner) { r.err = fmt.Errorf("%w: no session", runner.ErrRunnerOffline) })
		strandGateSweep(t, srv, fake)
		seen := fake.seen()
		probes, stops := rn.seen()
		if seen.run.State != types.RunStarting || seen.cas != 0 || seen.hint != "" || len(stops) != 0 || strandGateRevoked(h, run.ID) {
			t.Fatalf("state %s, guarded writes %d, hint %q, stops %v; want the run left to its runner", seen.run.State, seen.cas, seen.hint, stops)
		}
		if probes != 1 {
			t.Errorf("probes %d, want 1", probes)
		}
	})
}

// TestGatedStrand_S11dDispatcherRunningCASOrders: the dispatcher's RUNNING write against the sweep's end, same ref and
// no exec id. Landed after the claim read and before the locked read: no end, no stop, still RUNNING. Landed between
// the locked read and the end's write: that write loses, no stop. The end first: the dispatcher's write loses, it
// stops its own sandbox, and the run never reads RUNNING.
func TestGatedStrand_S11dDispatcherRunningCASOrders(t *testing.T) {
	held := runner.Status{State: types.RunStarting, GateState: "held"}
	t.Run("before the locked read", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, held)
		var won bool
		rn.set(func(r *strandGateRunner) {
			r.onProbe = func(n int) {
				if n == 1 {
					won = strandGateDispatcherCAS(srv, run)
				}
			}
		})
		strandGateSweep(t, srv, fake)
		seen := fake.seen()
		_, stops := rn.seen()
		if !won || seen.run.State != types.RunRunning || seen.cas != 0 || len(stops) != 0 || strandGateRevoked(h, run.ID) {
			t.Fatalf("dispatcher won %v, state %s, guarded writes %d, stops %v; want RUNNING untouched", won, seen.run.State, seen.cas, stops)
		}
	})
	t.Run("between the locked read and the write", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, held)
		var won bool
		fake.set(func(s *strandGateStore) { s.beforeCAS = func() { won = strandGateDispatcherCAS(srv, run) } })
		strandGateSweep(t, srv, fake)
		seen := fake.seen()
		_, stops := rn.seen()
		if !won || seen.run.State != types.RunRunning || seen.cas != 1 || len(stops) != 0 || strandGateRevoked(h, run.ID) {
			t.Fatalf("dispatcher won %v, state %s, guarded writes %d, stops %v; want the end's write lost and no stop", won, seen.run.State, seen.cas, stops)
		}
	})
	t.Run("the end first", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, held)
		strandGateSweep(t, srv, fake)
		strandGateEnded(t, h, rn, fake, run)
		if strandGateDispatcherCAS(srv, run) {
			t.Fatal("the dispatcher's RUNNING write won after the end")
		}
		seen := fake.seen()
		_, stops := rn.seen()
		if seen.run.State != types.RunFailed || seen.everRunning || len(stops) != 2 {
			t.Fatalf("state %s (ever RUNNING %v), stops %v; want FAILED, never RUNNING, and the dispatcher's own stop", seen.run.State, seen.everRunning, stops)
		}
	})
}

// TestGatedStrand_S11eReleaseHoldsTheLock: while a release holds the run's lock the sweep skips the run, with no
// write and no stop, and a pass after the unlock ends it. A held pod whose stop failed after FAILED (a teardown_error
// row) is stopped by the terminal-sandbox sweep.
func TestGatedStrand_S11eReleaseHoldsTheLock(t *testing.T) {
	t.Run("lock held, then released", func(t *testing.T) {
		run := strandGateRun(false, "")
		srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
		_, unlock, ok := srv.tryLockRunOp(context.Background(), run.ID)
		if !ok {
			t.Fatal("take the run's lock")
		}
		strandGateSweep(t, srv, fake)
		seen := fake.seen()
		if _, stops := rn.seen(); seen.run.State != types.RunStarting || seen.cas != 0 || seen.reads != 0 || len(stops) != 0 {
			t.Fatalf("state %s, guarded writes %d, reads %d, stops %v; want the run skipped", seen.run.State, seen.cas, seen.reads, stops)
		}
		unlock()
		fake.set(func(s *strandGateStore) { s.claimable = true }) // the claim's lease went stale again
		strandGateSweep(t, srv, fake)
		strandGateEnded(t, h, rn, fake, run)
	})
	t.Run("stop failed, then the terminal-sandbox sweep", func(t *testing.T) {
		run := strandGateRun(false, "")
		srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
		rn.set(func(r *strandGateRunner) { r.stopErr = errors.New("injected stop failure") })
		strandGateSweep(t, srv, fake)
		strandGateEnded(t, h, rn, fake, run)
		if n := strandGateRows(h, run.ID, "run.reconcile", "failure", "teardown_error"); n != 1 {
			t.Fatalf("%d teardown_error rows, want 1", n)
		}
		if ref := fake.seen().run.SandboxRef; ref != run.SandboxRef {
			t.Fatalf("ref %q after a failed stop, want it kept", ref)
		}
		rn.set(func(r *strandGateRunner) { r.stopErr = nil })
		if _, err := srv.SweepTerminalSandboxes(context.Background()); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if _, stops := rn.seen(); len(stops) != 2 || stops[1] != run.SandboxRef {
			t.Fatalf("StopSandbox %v, want the terminal-sandbox sweep's stop of the held pod", stops)
		}
	})
}

// TestGatedStrand_S17StartLeftByAFailedWrite: a run left STARTING by a failed STARTING-to-FAILED write after a
// release error, its dispatch returned: once its lease is stale the sweep ends it FAILED from STARTING with the tail
// (the stop had failed, so the pod is still there, held or released), and the existing paths run when the pod is gone.
func TestGatedStrand_S17StartLeftByAFailedWrite(t *testing.T) {
	for _, gate := range []string{"held", "released"} {
		t.Run(gate, func(t *testing.T) {
			run := strandGateRun(false, "")
			srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: gate})
			strandGateSweep(t, srv, fake)
			strandGateEnded(t, h, rn, fake, run)
		})
	}
	t.Run("pod gone", func(t *testing.T) {
		run := strandGateRun(false, "")
		srv, rn, fake, _ := strandGateFixture(t, run, runner.Status{State: types.RunStopped, Message: "sandbox not found"})
		srv.strandGrace = time.Millisecond
		strandGateSweep(t, srv, fake)
		srv.WaitBackground()
		seen := fake.seen()
		if seen.run.State != types.RunFailed || !strings.Contains(seen.hint, "never exec'd") {
			t.Fatalf("state %s, hint %q; want the strand guard's FAILED end", seen.run.State, seen.hint)
		}
		if probes, _ := rn.seen(); probes != 1 {
			t.Errorf("probes %d, want 1", probes)
		}
	})
}

// TestGatedStrand_SweepFallbackProbeSample: an interactive server STARTING run (empty exec id) whose rule probe
// fails transiently, and whose sweep probe then answers released and exited 0, is ended by the held-start rule from
// that sample: FAILED from STARTING, never COMPLETED by the exit path, and no watcher.
func TestGatedStrand_SweepFallbackProbeSample(t *testing.T) {
	zero := 0
	run := strandGateRun(true, "")
	srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStopped, ExitCode: &zero, GateState: "released"})
	rn.set(func(r *strandGateRunner) {
		r.err = errors.New("injected transient probe failure")
		r.onProbe = func(n int) {
			if n == 2 {
				rn.set(func(r *strandGateRunner) { r.err = nil })
			}
		}
	})
	strandGateSweep(t, srv, fake)
	if p, _ := rn.seen(); p != 2 {
		t.Fatalf("probes %d, want the failed rule probe and the sweep's own", p)
	}
	strandGateEnded(t, h, rn, fake, run)
}

// strandGateWatch starts a watcher on run and returns a channel closed when it stops.
func strandGateWatch(t *testing.T, srv *Server, run types.AgentRun) <-chan struct{} {
	t.Helper()
	prev := reconcileWatchIntervalNS.Swap(int64(2 * time.Millisecond))
	t.Cleanup(func() { reconcileWatchIntervalNS.Store(prev) })
	done := make(chan struct{})
	srv.goBackground(func() {
		srv.reconcileWatch(srv.cfg.BaseCtx, run.ID, run.SandboxRef, run.AgentExecID)
		close(done)
	})
	return done
}

// TestGatedStrand_WatcherRule pins the watcher's half of the rule: a held start a watcher adopted ends and the watcher
// stops; a RUNNING gated run is read under the lock once, then never again; a lock found busy is tried next tick.
func TestGatedStrand_WatcherRule(t *testing.T) {
	t.Run("held start ends", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
		select {
		case <-strandGateWatch(t, srv, run):
		case <-time.After(5 * time.Second):
			t.Fatal("the watcher kept watching a held start it could end")
		}
		strandGateEnded(t, h, rn, fake, run)
	})
	t.Run("RUNNING gated run read once", func(t *testing.T) {
		run := strandGateRun(true, "")
		run.State = types.RunRunning
		srv, rn, fake, _ := strandGateFixture(t, run, runner.Status{State: types.RunRunning, GateState: "released"})
		done := strandGateWatch(t, srv, run)
		deadline := time.Now().Add(5 * time.Second)
		for p, _ := rn.seen(); p < 8 && time.Now().Before(deadline); p, _ = rn.seen() {
			time.Sleep(5 * time.Millisecond)
		}
		select {
		case <-done:
			t.Fatal("the watcher stopped on a RUNNING run")
		default:
		}
		seen := fake.seen()
		if p, stops := rn.seen(); p < 8 || seen.reads != 1 || seen.cas != 0 || len(stops) != 0 {
			t.Fatalf("probes %d, reads %d, guarded writes %d, stops %v; want one locked read over every tick", p, seen.reads, seen.cas, stops)
		}
	})
	t.Run("lock busy, tried next tick", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
		_, unlock, ok := srv.tryLockRunOp(context.Background(), run.ID)
		if !ok {
			t.Fatal("take the run's lock")
		}
		var once sync.Once
		rn.set(func(r *strandGateRunner) {
			r.onProbe = func(n int) {
				if n == 3 {
					if seen := fake.seen(); seen.reads != 0 {
						t.Errorf("reads %d while the lock was busy, want 0", seen.reads)
					}
					once.Do(unlock)
				}
			}
		})
		select {
		case <-strandGateWatch(t, srv, run):
		case <-time.After(5 * time.Second):
			once.Do(unlock)
			t.Fatal("the watcher never ended the held start once its lock was free")
		}
		strandGateEnded(t, h, rn, fake, run)
	})
}

// TestGatedStrand_EndGatedStartOutcomes pins endGatedStart's decision under the run's lock, row by row.
func TestGatedStrand_EndGatedStartOutcomes(t *testing.T) {
	cases := []struct {
		name  string
		prep  func(t *testing.T, srv *Server, fake *strandGateStore) func()
		want  gatedEnd
		state types.RunState
	}{
		{name: "lock busy", want: gatedEndBusy, state: types.RunStarting,
			prep: func(t *testing.T, srv *Server, fake *strandGateStore) func() {
				_, unlock, ok := srv.tryLockRunOp(context.Background(), fake.seen().run.ID)
				if !ok {
					t.Fatal("take the run's lock")
				}
				return unlock
			}},
		{name: "read error", want: gatedEndBusy, state: types.RunStarting,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) { s.readErr = errors.New("injected read failure") })
				return func() {}
			}},
		{name: "write lost", want: gatedEndBusy, state: types.RunRunning,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) {
					s.beforeCAS = func() { fake.set(func(s *strandGateStore) { s.move(types.RunStarting, types.RunRunning) }) }
				})
				return func() {}
			}},
		{name: "ref changed", want: gatedEndObsolete, state: types.RunStarting,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) { s.run.SandboxRef = "wardyn-agent-other" })
				return func() {}
			}},
		{name: "exec id changed, RUNNING", want: gatedEndObsolete, state: types.RunRunning,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) { s.run.AgentExecID, s.run.State = "exec-2", types.RunRunning })
				return func() {}
			}},
		{name: "KILLED", want: gatedEndObsolete, state: types.RunKilled,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) { s.run.State = types.RunKilled })
				return func() {}
			}},
		{name: "RUNNING, same ref and exec id", want: gatedEndRunning, state: types.RunRunning,
			prep: func(_ *testing.T, _ *Server, fake *strandGateStore) func() {
				fake.set(func(s *strandGateStore) { s.run.State = types.RunRunning })
				return func() {}
			}},
		{name: "all hold", want: gatedEndEnded, state: types.RunFailed,
			prep: func(*testing.T, *Server, *strandGateStore) func() { return func() {} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := strandGateRun(true, "")
			srv, rn, fake, _ := strandGateFixture(t, run, runner.Status{State: types.RunStarting, GateState: "held"})
			release := tc.prep(t, srv, fake)
			got := srv.endGatedStart(context.Background(), run.ID, run.SandboxRef, run.AgentExecID, "held")
			release()
			_, stops := rn.seen()
			if got != tc.want || fake.seen().run.State != tc.state || (len(stops) != 0) != (tc.want == gatedEndEnded) {
				t.Fatalf("outcome %d, state %s, stops %v; want %d, %s", got, fake.seen().run.State, stops, tc.want, tc.state)
			}
		})
	}
}

// TestGatedStrand_WatcherUndecidedNeverFinalizes: a released pod may already read terminal. While the held start is
// undecided (its lock held, or its read failing) the watcher handles nothing else and probes again; once it can
// decide, the run ends FAILED by the held-start rule, never COMPLETED by the exit path. A watcher whose run no longer
// holds the ref or exec id it read stops with nothing done, terminal status or not. A current RUNNING run whose pod
// reads terminal is ended by the exit path as any run.
func TestGatedStrand_WatcherUndecidedNeverFinalizes(t *testing.T) {
	zero := 0
	exited := runner.Status{State: types.RunStopped, ExitCode: &zero, GateState: "released"}
	t.Run("lock busy, then free", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, exited)
		_, unlock, ok := srv.tryLockRunOp(context.Background(), run.ID)
		if !ok {
			t.Fatal("take the run's lock")
		}
		var once sync.Once
		rn.set(func(r *strandGateRunner) {
			r.onProbe = func(n int) {
				if n == 3 {
					if seen := fake.seen(); seen.reads != 0 || seen.run.State != types.RunStarting {
						t.Errorf("reads %d, state %s while the lock was busy; want 0, STARTING", seen.reads, seen.run.State)
					}
					once.Do(unlock)
				}
			}
		})
		select {
		case <-strandGateWatch(t, srv, run):
		case <-time.After(5 * time.Second):
			once.Do(unlock)
			t.Fatal("the watcher never ended the held start once its lock was free")
		}
		strandGateEnded(t, h, rn, fake, run)
	})
	t.Run("read error, then retried", func(t *testing.T) {
		run := strandGateRun(true, "")
		srv, rn, fake, h := strandGateFixture(t, run, exited)
		fake.set(func(s *strandGateStore) { s.readErr = errors.New("injected read failure") })
		select {
		case <-strandGateWatch(t, srv, run):
		case <-time.After(5 * time.Second):
			t.Fatal("the watcher never ended the held start after a failed read")
		}
		strandGateEnded(t, h, rn, fake, run)
		if p, _ := rn.seen(); p < 2 {
			t.Errorf("probes %d, want the failed tick and a later one", p)
		}
	})
	for _, tc := range []struct {
		name string
		row  func(r *types.AgentRun)
	}{
		{"stale ref", func(r *types.AgentRun) { r.SandboxRef = "wardyn-agent-other" }},
		{"stale exec id", func(r *types.AgentRun) { r.AgentExecID, r.State = "exec-2", types.RunRunning }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := strandGateRun(true, "")
			srv, rn, fake, h := strandGateFixture(t, run, exited)
			fake.set(func(s *strandGateStore) { tc.row(&s.run) })
			want := fake.seen().run.State
			select {
			case <-strandGateWatch(t, srv, run):
			case <-time.After(5 * time.Second):
				t.Fatal("an obsolete watcher kept watching")
			}
			seen := fake.seen()
			if _, stops := rn.seen(); seen.run.State != want || seen.cas != 0 || seen.hint != "" || len(stops) != 0 || strandGateRevoked(h, run.ID) {
				t.Fatalf("state %s, guarded writes %d, hint %q, stops %v; want the watcher stopped with nothing done", seen.run.State, seen.cas, seen.hint, stops)
			}
		})
	}
	t.Run("matching RUNNING run exits", func(t *testing.T) {
		run := strandGateRun(true, "")
		run.State = types.RunRunning
		srv, rn, fake, h := strandGateFixture(t, run, exited)
		select {
		case <-strandGateWatch(t, srv, run):
		case <-time.After(5 * time.Second):
			t.Fatal("the watcher never ended a RUNNING run whose pod exited")
		}
		seen := fake.seen()
		_, stops := rn.seen()
		if seen.run.State != types.RunCompleted || seen.cas != 0 || seen.hint != "" || len(stops) != 1 || !strandGateRevoked(h, run.ID) {
			t.Fatalf("state %s, guarded writes %d, hint %q, stops %v; want COMPLETED by the exit path", seen.run.State, seen.cas, seen.hint, stops)
		}
	})
}

// TestGatedStrand_SweepPredicateRows pins sandbox_sweep.go's widened probe predicate on a terminal run with a ref,
// row by row. A stop is stopTerminalSandbox and then the revoke; the folder record row is forgotten only on the
// not-running path with no gate state.
func TestGatedStrand_SweepPredicateRows(t *testing.T) {
	zero := 0
	rows := []struct {
		name      string
		st        runner.Status
		err       error
		stop      bool
		forgotten bool // checked only when there is no stop
	}{
		{name: "1 probe error", err: errors.New("injected probe failure")},
		{name: "2 running, no gate state", st: runner.Status{State: types.RunRunning}, stop: true},
		{name: "2 running, released", st: runner.Status{State: types.RunRunning, GateState: "released"}, stop: true},
		{name: "3 not running, no gate state", st: runner.Status{State: types.RunStopped, ExitCode: &zero}, forgotten: true},
		{name: "4 pending held", st: runner.Status{State: types.RunStarting, GateState: "held"}, stop: true},
		{name: "5 pending released", st: runner.Status{State: types.RunStarting, GateState: "released", Message: "pulling"}, stop: true},
		{name: "6 ended released, succeeded", st: runner.Status{State: types.RunStopped, ExitCode: &zero, GateState: "released"}, stop: true},
		{name: "6 ended released, failed", st: runner.Status{State: types.RunFailed, GateState: "released"}, stop: true},
		{name: "7 not found", st: runner.Status{State: types.RunStopped, Message: "sandbox not found"}, forgotten: true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			h := newHarness(t)
			run := sweepRun(types.RunFailed, "wardyn-agent-sweep")
			rn := &strandGateRunner{fakeRunner: &fakeRunner{}, st: row.st, err: row.err}
			cfg := baseTestConfig(h, &sweepStore{runs: []types.AgentRun{run}})
			cfg.Runner = rn
			cfg.Broker = h.broker
			srv := testServer(t, cfg)
			key := teardownRowKey{srv, run.ID, sandboxSweepAction}
			folderRecordRowsWritten.Store(key, struct{}{})
			t.Cleanup(func() { folderRecordRowsWritten.Delete(key) })
			if _, err := srv.SweepTerminalSandboxes(context.Background()); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			_, stops := rn.seen()
			if row.stop {
				if len(stops) != 1 || stops[0] != run.SandboxRef || !strandGateRevoked(h, run.ID) {
					t.Fatalf("StopSandbox %v, revoked %v; want one stop of %s and the revoke", stops, strandGateRevoked(h, run.ID), run.SandboxRef)
				}
				return
			}
			_, held := folderRecordRowsWritten.Load(key)
			if len(stops) != 0 || strandGateRevoked(h, run.ID) || held == row.forgotten {
				t.Fatalf("StopSandbox %v, revoked %v, folder row entry held %v; want no stop, no revoke, forgotten %v", stops, strandGateRevoked(h, run.ID), held, row.forgotten)
			}
		})
	}
	// Row 6 again with a folder record that cannot be read: the keep is still honoured (only the proxy is stopped),
	// and the row's entry is written, not forgotten by the not-running path.
	t.Run("6 ended released, folder keep honoured", func(t *testing.T) {
		h := newHarness(t)
		run := sweepRun(types.RunFailed, "wardyn-agent-kept")
		fake := &keptSweepStore{sweepStore: &sweepStore{runs: []types.AgentRun{run}, written: h.audit}, unreadable: run.ID}
		rn := &strandGateProxyRunner{strandGateRunner: &strandGateRunner{fakeRunner: &fakeRunner{},
			st: runner.Status{State: types.RunStopped, ExitCode: &zero, GateState: "released"}}}
		cfg := baseTestConfig(h, fake)
		cfg.Runner = rn
		cfg.Broker = h.broker
		srv := testServer(t, cfg)
		key := teardownRowKey{srv, run.ID, sandboxSweepAction}
		t.Cleanup(func() { folderRecordRowsWritten.Delete(key) })
		// Two passes while the record stays unreadable: the entry stays, the row is written once across both, and each
		// pass stops the proxy alone and revokes.
		for pass := 1; pass <= 2; pass++ {
			if _, err := srv.SweepTerminalSandboxes(context.Background()); err != nil {
				t.Fatalf("pass %d: sweep: %v", pass, err)
			}
			_, stops := rn.seen()
			rn.mu.Lock()
			proxied := slices.Clone(rn.proxied)
			rn.mu.Unlock()
			h.broker.mu.Lock()
			revokes := 0
			for _, id := range h.broker.revoked {
				if id == run.ID {
					revokes++
				}
			}
			h.broker.mu.Unlock()
			_, held := folderRecordRowsWritten.Load(key)
			if len(stops) != 0 || len(proxied) != pass || !held || revokes != pass {
				t.Fatalf("pass %d: StopSandbox %v, StopProxy %v, entry held %v, revokes %d; want the sandbox kept, its proxy stopped and a revoke each pass, the row held",
					pass, stops, proxied, held, revokes)
			}
			if n := strandGateRows(h, run.ID, sandboxSweepAction, "failure", "folder_record_error"); n != 1 {
				t.Fatalf("pass %d: %d folder_record_error rows, want 1 across the passes", pass, n)
			}
		}
	})
}
