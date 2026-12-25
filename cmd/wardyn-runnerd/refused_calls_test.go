// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/offline"
	"github.com/cjohnstoniv/wardyn/internal/runner/runneragent"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// revivingSub is a runner's substrate whose start and proxy replace answer startErr and replaceErr. during, when set,
// runs inside the call, and onStop inside a proxy stop.
type revivingSub struct {
	substrate.Substrate
	startErr, replaceErr error
	during, onStop       func()
	starts, stops        int
}

func (s *revivingSub) Name() string { return "docker" }

func (s *revivingSub) StopProxy(context.Context, string) error {
	s.stops++
	if s.onStop != nil {
		s.onStop()
	}
	return nil
}

func (s *revivingSub) StartSandbox(context.Context, string) error {
	if s.during != nil {
		s.during()
	}
	if s.startErr == nil {
		s.starts++
	}
	return s.startErr
}

func (s *revivingSub) CanReplaceProxy(context.Context, string) error { return nil }
func (s *revivingSub) EnsureProxyImage(context.Context) error        { return nil }
func (s *revivingSub) ReplaceProxy(context.Context, string, []byte) error {
	if s.during != nil {
		s.during()
	}
	return s.replaceErr
}

// refusedCalls is one run on a registered runner: its dispatcher and lifecycle manager wired as runnerRuntimeWith
// wires them, over sub.
type refusedCalls struct {
	t        *testing.T
	dir      string
	runnerID uuid.UUID
	id       uuid.UUID
	ref      string
	sub      *revivingSub
	m        *offline.Manager
	d        *runneragent.Dispatcher
	peer     *runnerwire.Peer
	lease    runnerwire.Lease
	answered func() // set by a test whose substrate waits for the call's answer
}

func newRefusedCalls(t *testing.T) *refusedCalls {
	t.Helper()
	f := &refusedCalls{t: t, dir: t.TempDir(), runnerID: uuid.New(), id: uuid.New(), sub: &revivingSub{}}
	f.ref = placement.RunnerRefPrefix(f.runnerID.String()) + f.id.String()
	a, b := runnerwire.Loopback()
	f.peer = runnerwire.NewPeer(a, runnerwire.PeerConfig{})
	t.Cleanup(func() { f.peer.Close(); b.Close() })
	f.open()
	t.Cleanup(func() { _ = f.m.Close() })
	now := time.Now()
	if err := errors.Join(f.m.Clock(runnerwire.Hello{ServerTime: now}, now), f.m.BeforeReady(t.Context(), f.peer, false)); err != nil {
		t.Fatal(err)
	}
	f.lease = runnerwire.Lease{RunID: f.id, TokenRenewedAt: now, EndsAt: now.Add(3 * time.Hour)}
	spec := runner.SandboxSpec{RunID: f.id}
	if err := f.m.Lease(t.Context(), f.lease); err != nil {
		t.Fatal(err)
	}
	if err := f.m.BeforeCreate(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.m.Created(t.Context(), spec, f.id.String()),
		f.m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", f.id, uuid.Nil, nil)); err != nil {
		t.Fatal(err)
	}
	return f
}

// open opens the runner's saved state, as its process does at start.
func (f *refusedCalls) open() {
	f.t.Helper()
	var err error
	f.m, err = offline.New(f.dir, f.runnerID, f.sub, uuid.UUID.String,
		func(context.Context, uuid.UUID, string) (int64, bool, error) { return 0, true, nil }, func(uuid.UUID) error { return nil })
	if err != nil {
		f.t.Fatal(err)
	}
	m := f.m
	f.d, err = runneragent.New(runneragent.Config{
		RunnerID: f.runnerID.String(), Substrate: f.sub, HoldsSandbox: m.HoldsSandbox, Covered: m.CoversRef,
		BeforeCreate: m.BeforeCreate, Created: m.Created, CreateFailed: m.CreateFailed,
		BeforeRefCall: m.BeforeRefCall, AfterRefCall: m.AfterRefCall, CheckSelftest: m.CheckSelftest,
		MutationFinished: m.MutationFinished, ExecutionResult: m.ExecutionResult,
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// call is one call's answer, as the organisation reads it off the wire.
func (f *refusedCalls) call(method string, args any) error {
	f.t.Helper()
	data, err := runnerwire.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.d.Call(f.t.Context(), f.peer, 1, method, data); err != nil {
		return runnerwire.ErrorFor(err).Err()
	}
	return nil
}

func (f *refusedCalls) start(generation uuid.UUID) error {
	f.t.Helper()
	return f.call(runnerwire.MethodStart, runnerwire.RefArgs{Ref: f.ref, ExecutionGeneration: generation})
}

func (f *refusedCalls) replace() error {
	f.t.Helper()
	return f.call(runnerwire.MethodReplaceProxy, runnerwire.ReplaceProxyArgs{Ref: f.ref, CfgJSON: []byte(`{"run_id":"` + f.id.String() + `"}`)})
}

// blockSaves makes every save of the runner's state fail until the returned func runs.
func (f *refusedCalls) blockSaves() (unblock func()) {
	f.t.Helper()
	tmp := filepath.Join(f.dir, "offline", "state.tmp")
	if err := os.MkdirAll(filepath.Join(tmp, "block"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(tmp); err != nil {
			f.t.Fatal(err)
		}
	}
}

// lapse lets the run's lease run out.
func (f *refusedCalls) lapse() {
	f.t.Helper()
	short := f.lease
	short.EndsAt = time.Now().Add(20 * time.Millisecond)
	if err := f.m.Lease(f.t.Context(), short); err != nil {
		f.t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
}

// renew leases the run anew, as the organisation does before a replace.
func (f *refusedCalls) renew() {
	f.t.Helper()
	if err := f.m.Lease(f.t.Context(), f.lease); err != nil {
		f.t.Fatal(err)
	}
}

// contain applies the organisation's queued stop of the run's proxy.
func (f *refusedCalls) contain() {
	a, b := runnerwire.Loopback()
	defer b.Close()
	down := runnerwire.NewPeer(a, runnerwire.PeerConfig{})
	down.Close() // the action applies; only its receipt cannot be sent
	_ = f.m.Pending(f.t.Context(), down, []runnerwire.PendingAction{{ID: uuid.New(), RunID: f.id, Ref: f.ref, Kind: types.RunnerActionStopProxy}})
}

// generation leases the run a fresh execution generation; a contained run's lease is refused.
func (f *refusedCalls) generation() uuid.UUID {
	f.lease.ExecutionGeneration = uuid.New()
	_ = f.m.Lease(f.t.Context(), f.lease)
	return f.lease.ExecutionGeneration
}

// saved is the run as the runner's state file holds it.
func (f *refusedCalls) saved() map[string]any {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "offline", "state.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Runs map[uuid.UUID]map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		f.t.Fatal(err)
	}
	if st.Runs[f.id] == nil {
		f.t.Fatalf("the state file holds no run %s: %s", f.id, b)
	}
	return st.Runs[f.id]
}

// A start refused before the agent ran leaves the run as it was: the state file unchanged, its proxy left running,
// and the next start, under a generation of its own, goes through, after a runner restart too. A generation that
// started the agent is never started again.
func TestAStartRefusedBeforeTheAgentRanIsTakenBack(t *testing.T) {
	for name, tc := range map[string]struct{ executed, restart bool }{
		"a run never executed":                    {},
		"a run whose agent ran before":            {executed: true},
		"a run whose agent ran before, restarted": {executed: true, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusedCalls(t)
			want := 1
			if tc.executed {
				want = 2
				if err := f.start(f.generation()); err != nil {
					t.Fatal(err)
				}
			}
			f.sub.startErr = fmt.Errorf("%w: a host folder is not where it was", runner.ErrAgentNotStarted)
			refused := f.generation()
			before := f.saved()
			if err := f.start(refused); !errors.Is(err, runner.ErrAgentNotStarted) {
				t.Fatalf("start = %v, want runner.ErrAgentNotStarted", err)
			}
			if err := f.m.CheckLapses(t.Context()); err != nil {
				t.Fatal(err)
			}
			if after := f.saved(); !reflect.DeepEqual(after, before) || f.sub.stops != 0 {
				t.Fatalf("after the refusal: %d proxy stops, saved run %v; want 0 and %v", f.sub.stops, after, before)
			}
			if tc.restart {
				f.reopen(nil)
			}
			f.sub.startErr = nil
			gen := f.generation()
			if err := f.start(gen); err != nil {
				t.Fatalf("the start once the folder is back = %v", err)
			}
			res, err := f.m.ExecutionResult(t.Context(), f.id.String(), gen)
			if err != nil || res.ExecID != runner.MainProcessExecID || f.sub.starts != want {
				t.Fatalf("execution %+v, %v, %d starts; want the main process and %d", res, err, f.sub.starts, want)
			}
			if err := f.start(gen); err == nil || f.sub.starts != want {
				t.Fatalf("the same generation again = %v, %d starts; want it refused", err, f.sub.starts)
			}
		})
	}
}

// reopen restarts the runner's process on its saved state and connects it.
func (f *refusedCalls) reopen(edit func(state map[string]any)) {
	f.t.Helper()
	if err := f.m.Close(); err != nil {
		f.t.Fatal(err)
	}
	if edit != nil {
		path := filepath.Join(f.dir, "offline", "state.json")
		b, err := os.ReadFile(path)
		if err != nil {
			f.t.Fatal(err)
		}
		var state map[string]any
		if err := json.Unmarshal(b, &state); err != nil {
			f.t.Fatal(err)
		}
		edit(state)
		if b, err = json.Marshal(state); err == nil {
			err = os.WriteFile(path, b, 0o600)
		}
		if err != nil {
			f.t.Fatal(err)
		}
	}
	f.open()
	now := time.Now()
	if err := errors.Join(f.m.Clock(runnerwire.Hello{ServerTime: now}, now), f.m.BeforeReady(f.t.Context(), f.peer, false)); err != nil {
		f.t.Fatal(err)
	}
}

// A start the runner cannot record is never sent. It is answered as not started, and the next start goes through, once
// the runner's saved state is known not to hold the attempt: here the state has room for the run but not for the
// attempt, or an earlier change is still unsaved.
func TestAStartThatCannotBeRecordedIsTakenBack(t *testing.T) {
	t.Run("the save of the attempt fails once", func(t *testing.T) {
		f := newRefusedCalls(t)
		f.generation()
		size := func() int {
			st, err := os.Stat(filepath.Join(f.dir, "offline", "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			return int(st.Size())
		}
		pad := func(n int) func(map[string]any) {
			return func(state map[string]any) {
				run := state["runs"].(map[string]any)[f.id.String()].(map[string]any)
				run["substrate"] = strings.Repeat("x", n)
			}
		}
		f.reopen(pad(1))
		f.generation()
		const limit, room = 64 << 20, 40 // an attempt takes about 60 bytes
		f.reopen(pad(1 + limit - room - size()))
		refused := f.generation()
		before, stops := f.saved(), f.sub.stops
		if err := f.start(refused); !errors.Is(err, runner.ErrAgentNotStarted) || f.sub.starts != 0 {
			t.Fatalf("start = %v, %d starts; want runner.ErrAgentNotStarted and none", err, f.sub.starts)
		}
		if err := f.m.CheckLapses(t.Context()); err != nil {
			t.Fatal(err)
		}
		if after := f.saved(); !reflect.DeepEqual(after, before) || f.sub.stops != stops {
			t.Fatalf("the refused start changed the saved run, or stopped its proxy (%d stops, %d before)", f.sub.stops, stops)
		}
		f.reopen(pad(1))
		if err := f.start(f.generation()); err != nil || f.sub.starts != 1 {
			t.Fatalf("the next start = %v, %d starts; want it done", err, f.sub.starts)
		}
	})
	t.Run("an earlier change is still unsaved", func(t *testing.T) {
		f := newRefusedCalls(t)
		refused := f.generation()
		unblock := f.blockSaves()
		if err := f.m.Lease(t.Context(), f.lease); err == nil {
			t.Fatal("a lease was saved; want the save to fail")
		}
		if err := f.start(refused); !errors.Is(err, runner.ErrAgentNotStarted) || f.sub.starts != 0 {
			t.Fatalf("start = %v, %d starts; want runner.ErrAgentNotStarted and none", err, f.sub.starts)
		}
		unblock()
		gen := f.generation()
		if err := f.start(gen); err != nil || f.sub.starts != 1 {
			t.Fatalf("the next start = %v, %d starts; want it done", err, f.sub.starts)
		}
		// The agent runs under gen, so a repeat of its start is never answered as not started.
		f.blockSaves()
		_ = f.m.Lease(t.Context(), f.lease)
		if err := f.start(gen); err == nil || errors.Is(err, runner.ErrAgentNotStarted) || f.sub.starts != 1 {
			t.Fatalf("the same generation again = %v, %d starts; want a refusal that does not say the agent was not started", err, f.sub.starts)
		}
	})
}

// A start the runner can neither record nor take back in its saved state stays attempted, though it was never sent.
func TestAStartWhoseRecordCannotBeTakenBackStaysAttempted(t *testing.T) {
	f := newRefusedCalls(t)
	gen := f.generation()
	unblock := f.blockSaves()
	if err := f.start(gen); err == nil || errors.Is(err, runner.ErrAgentNotStarted) || f.sub.starts != 0 {
		t.Fatalf("start = %v, %d starts; want an error that does not say the agent was not started, and none", err, f.sub.starts)
	}
	unblock()
	if res, err := f.m.ExecutionResult(t.Context(), f.id.String(), gen); err != nil || !res.Attempted || res.ExecID != "" {
		t.Fatalf("execution = %+v, %v; want the attempt kept", res, err)
	}
	if err := f.start(gen); err == nil || errors.Is(err, runner.ErrAgentNotStarted) || f.sub.starts != 0 {
		t.Fatalf("the same generation again = %v, %d starts; want it refused", err, f.sub.starts)
	}
}

// Any other failed start, and a refused one the runner cannot take back, keeps the attempt: the organisation is not
// told the agent did not run, the proxy is stopped, and no later start is admitted.
func TestAStartThatMayHaveRunStaysAttempted(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		during func(f *refusedCalls)
	}{
		"the engine failed the start":     {err: errors.New("docker: start agent: connection reset")},
		"the state cannot be saved":       {err: runner.ErrAgentNotStarted, during: func(f *refusedCalls) { f.blockSaves() }},
		"the run was contained meanwhile": {err: runner.ErrAgentNotStarted, during: (*refusedCalls).contain},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusedCalls(t)
			f.sub.startErr = tc.err
			if tc.during != nil {
				f.sub.during = func() { tc.during(f) }
			}
			gen := f.generation()
			if err := f.start(gen); err == nil || errors.Is(err, runner.ErrAgentNotStarted) {
				t.Fatalf("start = %v, want an error that does not say the agent was not started", err)
			}
			f.blockSaves()()
			res, err := f.m.ExecutionResult(t.Context(), f.id.String(), gen)
			if err != nil || !res.Attempted || res.ExecID != "" || res.MutationFailure == nil || f.sub.stops == 0 {
				t.Fatalf("after the failure: %+v, %v, %d proxy stops; want the attempt kept as a failed change", res, err, f.sub.stops)
			}
			f.sub.startErr, f.sub.during = nil, nil
			if err := f.start(f.generation()); err == nil || f.sub.starts != 0 {
				t.Fatalf("the next start = %v, %d starts; want it refused", err, f.sub.starts)
			}
		})
	}
}

// A proxy replace refused before the old proxy was touched leaves that proxy running and records no failed change, and
// the answer does not say the proxy may be gone, so the organisation reports it kept. The next replace goes through.
func TestAReplaceRefusedBeforeTheProxyWasTouchedKeepsIt(t *testing.T) {
	f := newRefusedCalls(t)
	f.sub.replaceErr = errors.New("docker: replace proxy: the sink key of the run's proxy cannot be read")
	before := f.saved()
	if err := f.replace(); err == nil || errors.Is(err, runner.ErrProxyReplaceFailed) {
		t.Fatalf("replace = %v, want a refusal that does not say the proxy may be gone", err)
	}
	if err := f.m.CheckLapses(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after := f.saved(); !reflect.DeepEqual(after, before) || f.sub.stops != 0 {
		t.Fatalf("after the refusal: %d proxy stops, saved run %v; want 0 and %v", f.sub.stops, after, before)
	}
	f.sub.replaceErr = nil
	if err := f.replace(); err != nil || f.sub.stops != 0 {
		t.Fatalf("the next replace = %v, %d proxy stops; want it done and none", err, f.sub.stops)
	}
}

// Whenever the runner stopped the run's proxy, the answer to a replace says the proxy may be gone, and so does the
// answer to every replace the runner refuses while it holds the run contained.
func TestAReplaceAfterWhichTheProxyIsStoppedSaysSo(t *testing.T) {
	refusal := errors.New("docker: replace proxy: the sink key of the run's proxy cannot be read")
	for name, tc := range map[string]struct {
		err    error
		during func(f *refusedCalls)
	}{
		"the old proxy was removed":                     {err: fmt.Errorf("%w: docker: start proxy: boom", runner.ErrProxyReplaceFailed)},
		"the replace went through but cannot be saved":  {during: func(f *refusedCalls) { f.blockSaves() }},
		"refused, and the run was contained meanwhile":  {err: refusal, during: (*refusedCalls).contain},
		"replaced, and the run was contained meanwhile": {during: (*refusedCalls).contain},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusedCalls(t)
			f.sub.replaceErr = tc.err
			if tc.during != nil {
				f.sub.during = func() { tc.during(f) }
			}
			if err := f.replace(); !errors.Is(err, runner.ErrProxyReplaceFailed) || f.sub.stops == 0 {
				t.Fatalf("replace = %v, %d proxy stops; want runner.ErrProxyReplaceFailed and the proxy stopped", err, f.sub.stops)
			}
			f.blockSaves()()
			if err := f.m.CheckLapses(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.sub.replaceErr, f.sub.during = nil, nil
			if err := f.replace(); !errors.Is(err, runner.ErrProxyReplaceFailed) {
				t.Fatalf("the next replace = %v, want runner.ErrProxyReplaceFailed while the run is contained", err)
			}
		})
	}
}

// A replace refused before the old proxy was touched says the proxy may be gone when the runner's own lease check
// stopped that proxy meanwhile, is still stopping it, or is due to, whether or not the lease was renewed since.
func TestAReplaceRefusedWhileALapseStopsTheProxySaysSo(t *testing.T) {
	check := func(f *refusedCalls) {
		if err := f.m.CheckLapses(f.t.Context()); err != nil {
			f.t.Error(err)
		}
	}
	// stopping lapses the lease and returns with the check's stop of the proxy under way until the test's replace is
	// answered.
	stopping := func(f *refusedCalls) {
		begun, answered, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		f.sub.onStop = func() { close(begun); <-answered }
		f.lapse()
		go func() { defer close(done); check(f) }()
		<-begun
		f.answered = func() { close(answered); <-done; f.sub.onStop = nil }
	}
	for name, tc := range map[string]struct{ before, during func(f *refusedCalls) }{
		"stopped while the replace was prepared":               {during: func(f *refusedCalls) { f.lapse(); check(f) }},
		"stopped while it was prepared, then leased anew":      {during: func(f *refusedCalls) { f.lapse(); check(f); f.renew() }},
		"being stopped as it is refused":                       {during: stopping},
		"being stopped as it is refused, leased anew":          {during: func(f *refusedCalls) { stopping(f); f.renew() }},
		"being stopped since before it, leased anew":           {before: func(f *refusedCalls) { stopping(f); f.renew() }},
		"stopped before it, leased anew":                       {before: func(f *refusedCalls) { f.lapse(); check(f); f.renew() }},
		"lapsed while it was prepared, the stop still to come": {during: (*refusedCalls).lapse},
		"not admitted while the proxy is being stopped":        {before: stopping},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusedCalls(t)
			f.sub.replaceErr = errors.New("docker: replace proxy: the image of the run's proxy cannot be pulled")
			if tc.before != nil {
				tc.before(f)
			}
			if tc.during != nil {
				f.sub.during = func() { tc.during(f) }
			}
			err := f.replace()
			if f.answered != nil {
				f.answered()
			}
			if !errors.Is(err, runner.ErrProxyReplaceFailed) {
				t.Fatalf("replace = %v, want runner.ErrProxyReplaceFailed", err)
			}
			if check(f); f.sub.stops == 0 {
				t.Fatal("the proxy was not stopped")
			}
			f.sub.replaceErr, f.sub.during = nil, nil
			f.renew()
			if err := f.replace(); err != nil {
				t.Fatalf("the replace once the run is leased again = %v", err)
			}
		})
	}
}

// A substrate that cannot replace a proxy this way says so for a run whose proxy is stopped too: the organisation
// then replaces it another way.
func TestAnUnsupportedReplaceOfAStoppedProxyStaysUnsupported(t *testing.T) {
	f := newRefusedCalls(t)
	f.lapse()
	if err := f.m.CheckLapses(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.renew()
	f.sub.replaceErr = runner.ErrReviveUnsupported
	if err := f.replace(); !errors.Is(err, runner.ErrReviveUnsupported) {
		t.Fatalf("replace = %v, want runner.ErrReviveUnsupported", err)
	}
}
