// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// seedReleaseRunner is the start gate's runner whose ExecStream records each argv with the run's proxy start
// state at that moment, and exits with exit.
type seedReleaseRunner struct {
	*execOrderRunner
	smu      sync.Mutex
	streams  [][]string
	atStream []types.ProxyStartState
	exit     int
}

func (r *seedReleaseRunner) ExecStream(_ context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	state := r.d.st.get(r.d.run.ID, 1).State
	r.smu.Lock()
	r.streams = append(r.streams, spec.Argv)
	r.atStream = append(r.atStream, state)
	exit := r.exit
	r.smu.Unlock()
	return &runner.ExecSession{
		Stdin:  nopWriteCloser{io.Discard},
		Stdout: strings.NewReader(""),
		Stderr: strings.NewReader(""),
		Wait:   func() (int, error) { return exit, nil },
		Close:  func() error { return nil },
	}, nil
}

// releases is the proxy start state at each release exec, in order.
func (r *seedReleaseRunner) releases() []types.ProxyStartState {
	r.smu.Lock()
	defer r.smu.Unlock()
	var got []types.ProxyStartState
	for i, argv := range r.streams {
		if slices.Equal(argv, heldSeedReleaseArgv) {
			got = append(got, r.atStream[i])
		}
	}
	return got
}

func (d *dispatchReadback) dispatchInteractive() {
	d.srv.dispatchRun(context.Background(), d.run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: d.token, Image: "wardyn/claude-code:latest", Interactive: true,
		Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})
}

// createdEnv is a copy of the env the sandbox was created with.
func (d *dispatchReadback) createdEnv() map[string]string {
	d.rn.fakeRunner.mu.Lock()
	defer d.rn.fakeRunner.mu.Unlock()
	return maps.Clone(d.rn.fakeRunner.lastSpec.Env)
}

// newHeldSeedGate is the start gate, hold on, whose release exec exits with exit.
func newHeldSeedGate(t *testing.T, exit int) (*dispatchReadback, *seedReleaseRunner) {
	t.Helper()
	d, rn := newStartGate(t, hashHex([]byte("bytes")), true)
	sr := &seedReleaseRunner{execOrderRunner: rn, exit: exit}
	d.srv.cfg.Runner = sr
	return d, sr
}

// On: an interactive container run's task is created held, with no release before the proxy's report and
// exactly one after it, at enforced.
func TestStartAfterReadback_HeldSeedStartsAfterTheReport(t *testing.T) {
	sha := hashHex([]byte("bytes"))
	d, sr := newHeldSeedGate(t, 0)
	done := make(chan struct{})
	go func() { d.dispatchInteractive(); close(done) }()
	d.answered(t)
	time.Sleep(30 * time.Millisecond) // several polls of the hold
	env := d.createdEnv()
	if env[envHeldSeed] == "" {
		t.Fatalf("created env has no %s: %v", envHeldSeed, env)
	}
	if _, ok := env[envInteractiveSeed]; ok {
		t.Fatalf("created env still has %s", envInteractiveSeed)
	}
	if n := len(sr.releases()); n != 0 {
		t.Fatalf("release execs before the report = %d, want 0", n)
	}
	if got := d.st.State(); got != types.RunStarting {
		t.Fatalf("run state before the report = %s, want STARTING", got)
	}
	postLoaded(t, d.srv, d.run.ID, d.jti, sha)
	waitDone(t, done)
	if got := sr.releases(); len(got) != 1 || got[0] != types.ProxyStartEnforced {
		t.Fatalf("start state at each release exec = %v, want one at enforced", got)
	}
	if got := d.st.State(); got == types.RunFailed || got == types.RunStarting {
		t.Errorf("run state = %s, want it started", got)
	}
	ev := findAudit(d.audit.snapshot(), d.run.ID, "run.exec", "success")
	if ev == nil || !strings.Contains(string(ev.Data), `"reason":"seed_release"`) {
		t.Fatalf("want a run.exec success row with reason seed_release; got %v", ev)
	}
}

// On: an image whose agent-run cannot hold the task (the release exits 3) fails the run with its sandbox
// stopped.
func TestStartAfterReadback_HeldSeedOnAnOldImageFails(t *testing.T) {
	sha := hashHex([]byte("bytes"))
	d, _ := newHeldSeedGate(t, 3)
	done := make(chan struct{})
	go func() { d.dispatchInteractive(); close(done) }()
	d.answered(t)
	postLoaded(t, d.srv, d.run.ID, d.jti, sha)
	waitDone(t, done)
	if got := d.st.State(); got != types.RunFailed {
		t.Fatalf("run state = %s, want FAILED", got)
	}
	if d.rn.stopCount() < 1 {
		t.Errorf("sandbox stops = %d, want at least 1", d.rn.stopCount())
	}
	ev := findAudit(d.audit.snapshot(), d.run.ID, "run.exec", "failure")
	if ev == nil || !strings.Contains(string(ev.Data), `"reason":"seed_release"`) || !strings.Contains(string(ev.Data), `"exit_code":3`) {
		t.Fatalf("want a run.exec failure row with reason seed_release and exit_code 3; got %v", ev)
	}
}

// On: an interactive VM run with a task is still refused before the create, its env untouched.
func TestStartAfterReadback_VMBootSeedStillRefused(t *testing.T) {
	d, _ := newHeldSeedGate(t, 0)
	run := d.run
	run.MachineKind = types.MachineLinuxVM
	spec := runner.SandboxSpec{Env: map[string]string{envInteractiveSeed: "echo hi"}}
	called := false
	if !d.srv.startAfterReadbackRefused(context.Background(), run, spec, func() { called = true }) {
		t.Fatal("a VM run with a boot seed was not refused")
	}
	if !called {
		t.Error("done was not called")
	}
	if want := map[string]string{envInteractiveSeed: "echo hi"}; !maps.Equal(spec.Env, want) {
		t.Errorf("env = %v, want %v", spec.Env, want)
	}
	d.wantCreateFailure(t, "boot_seed_before_readback")
}

// On: a container run's boot seed is moved to the held variable, and the run is not refused.
func TestStartAfterReadback_ContainerSeedMovedNotRefused(t *testing.T) {
	d, _ := newHeldSeedGate(t, 0)
	spec := runner.SandboxSpec{Env: map[string]string{envInteractiveSeed: "echo hi"}}
	called := false
	if d.srv.startAfterReadbackRefused(context.Background(), d.run, spec, func() { called = true }) {
		t.Fatal("a container run with a boot seed was refused")
	}
	if called {
		t.Error("done was called")
	}
	if want := map[string]string{envHeldSeed: "echo hi"}; !maps.Equal(spec.Env, want) {
		t.Errorf("env = %v, want %v", spec.Env, want)
	}
	if ev := findAudit(d.audit.snapshot(), d.run.ID, "run.create", "failure"); ev != nil {
		t.Errorf("unexpected run.create failure row: %v", ev)
	}
}

// Off: the boot seed is left where it is, and nothing is released.
func TestStartAfterReadback_OffLeavesTheSeed(t *testing.T) {
	d, sr := newHeldSeedGate(t, 0)
	d.srv.cfg.StartAfterReadback = false
	d.dispatchInteractive()
	env := d.createdEnv()
	if env[envInteractiveSeed] == "" {
		t.Fatalf("created env has no %s: %v", envInteractiveSeed, env)
	}
	if _, ok := env[envHeldSeed]; ok {
		t.Fatalf("created env has %s", envHeldSeed)
	}
	if n := len(sr.releases()); n != 0 {
		t.Fatalf("release execs = %d, want 0", n)
	}
}

// extrasReadbackStore is the start gate's store answering the run's extra containers.
type extrasReadbackStore struct {
	*readbackDispatchStore
	cs []types.RunExtraContainer
}

func (s extrasReadbackStore) RunContainers(context.Context, uuid.UUID) ([]types.RunExtraContainer, error) {
	return s.cs, nil
}

// On: a run with an extra container that reaches dispatch (created before the setting, or queued) is failed before
// any create, so the extra's command never starts ahead of the readback, whether that readback is late or refused.
func TestStartAfterReadback_ExtraContainersNeverCreated(t *testing.T) {
	d, sr := newHeldSeedGate(t, 0)
	d.srv.cfg.Store = extrasReadbackStore{readbackDispatchStore: d.st,
		cs: []types.RunExtraContainer{{Name: "kernel", Image: kernelImage, Command: []string{"sh", "-c", "touch /work/x"}, CPUMillis: 250, MemoryMiB: 256}}}
	d.dispatch()
	d.rn.fakeRunner.mu.Lock()
	creates := d.rn.fakeRunner.createCalls
	d.rn.fakeRunner.mu.Unlock()
	if creates != 0 {
		t.Fatalf("creates = %d, want 0: the extra's command would start before the readback", creates)
	}
	if got := d.st.State(); got != types.RunFailed {
		t.Fatalf("run state = %s, want FAILED", got)
	}
	if n := len(sr.execs()); n != 0 {
		t.Errorf("agent execs = %d, want 0", n)
	}
	if p := d.st.get(d.run.ID, 1); p.State != "" {
		t.Errorf("a proxy start was recorded (%s): the refusal must come first", p.State)
	}
	d.wantCreateFailure(t, "extra_containers_before_readback")
}

// On: a run whose spec asks for the hold, on a placement that can keep extras and the held agent pod, is not
// refused, and nothing is failed or recorded.
func TestStartAfterReadback_ExtraContainersHeldNotRefused(t *testing.T) {
	d, _ := newHeldSeedGate(t, 0)
	d.srv.cfg.Runner = holdingRunner{d.rn.fakeRunner}
	spec := runner.SandboxSpec{GateAgent: true, Containers: []runner.ExtraContainer{{Name: "kernel", Image: kernelImage}}}
	called := false
	if d.srv.startAfterReadbackRefused(context.Background(), d.run, spec, func() { called = true }) {
		t.Fatal("a run whose sandbox can hold its extras was refused")
	}
	if called {
		t.Error("done was called")
	}
	if ev := findAudit(d.audit.snapshot(), d.run.ID, "run.create", "failure"); ev != nil {
		t.Errorf("unexpected run.create failure row: %v", ev)
	}
}

// gateOnlyRunner is a fakeRunner whose substrate holds its agent pod until the readback but runs no extra containers,
// so the extras-support condition is the only one that fails.
type gateOnlyRunner struct{ *fakeRunner }

func (g gateOnlyRunner) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	c, err := g.fakeRunner.Capabilities(ctx)
	c.GatedStart = true
	return c, err
}

// unreadableHoldingRunner reports every capability a holding runner does, with an error beside them, so the read
// error is the only condition that fails.
type unreadableHoldingRunner struct{ holdingRunner }

func (u unreadableHoldingRunner) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	c, _ := u.holdingRunner.Capabilities(ctx)
	return c, errors.New("caps down")
}

// With extras under the hold, each way the placement cannot keep it refuses before any create; every condition
// holding passes, and with the hold off nothing changes.
func TestStartAfterReadback_ExtraContainersHoldConditions(t *testing.T) {
	extras := []runner.ExtraContainer{{Name: "kernel", Image: kernelImage}}
	for _, tc := range []struct {
		name   string
		on     bool
		gate   bool
		runner func(*fakeRunner) runner.Runner
		refuse bool
	}{
		{name: "all hold", on: true, gate: true, runner: func(f *fakeRunner) runner.Runner { return holdingRunner{f} }},
		{name: "no GateAgent", on: true, runner: func(f *fakeRunner) runner.Runner { return holdingRunner{f} }, refuse: true},
		{name: "capabilities unreadable", on: true, gate: true, refuse: true,
			runner: func(f *fakeRunner) runner.Runner { return unreadableHoldingRunner{holdingRunner{f}} }},
		{name: "no extras support", on: true, gate: true, runner: func(f *fakeRunner) runner.Runner { return gateOnlyRunner{f} }, refuse: true},
		{name: "no gated start", on: true, gate: true, runner: func(f *fakeRunner) runner.Runner { return extrasRunner{f} }, refuse: true},
		{name: "readback off, no GateAgent", runner: func(f *fakeRunner) runner.Runner { return extrasRunner{f} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newHeldSeedGate(t, 0)
			d.srv.cfg.StartAfterReadback = tc.on
			d.srv.cfg.Runner = tc.runner(d.rn.fakeRunner)
			spec := runner.SandboxSpec{GateAgent: tc.gate, Containers: extras}
			called := false
			if got := d.srv.startAfterReadbackRefused(context.Background(), d.run, spec, func() { called = true }); got != tc.refuse {
				t.Fatalf("refused = %v, want %v", got, tc.refuse)
			}
			d.rn.fakeRunner.mu.Lock()
			creates := d.rn.fakeRunner.createCalls
			d.rn.fakeRunner.mu.Unlock()
			if creates != 0 {
				t.Errorf("creates = %d, want 0", creates)
			}
			if called != tc.refuse {
				t.Errorf("done called = %v, want %v", called, tc.refuse)
			}
			if tc.refuse {
				d.wantCreateFailure(t, "extra_containers_before_readback")
			} else if ev := findAudit(d.audit.snapshot(), d.run.ID, "run.create", "failure"); ev != nil {
				t.Errorf("unexpected run.create failure row: %v", ev)
			}
		})
	}
}

// Off: the same run is created with its extra container.
func TestStartAfterReadback_OffCreatesExtraContainers(t *testing.T) {
	d, _ := newHeldSeedGate(t, 0)
	d.srv.cfg.StartAfterReadback = false
	d.srv.cfg.Store = extrasReadbackStore{readbackDispatchStore: d.st,
		cs: []types.RunExtraContainer{{Name: "kernel", Image: kernelImage, CPUMillis: 250, MemoryMiB: 256}}}
	d.dispatch()
	d.rn.fakeRunner.mu.Lock()
	extras := len(d.rn.fakeRunner.lastSpec.Containers)
	d.rn.fakeRunner.mu.Unlock()
	if extras != 1 {
		t.Fatalf("created extras = %d, want 1", extras)
	}
}
