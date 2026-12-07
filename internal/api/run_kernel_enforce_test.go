// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kernel.enforce: on is refused whenever sensorBypassReason is non-empty (CC2, CC3, every VM), and wherever else it
// cannot be honoured, before the runner is asked for anything: the run fails with a run.dispatch row naming
// kernel_enforce_refused and is never started without it. Where it can be honoured, the spec carries it.
func TestDispatch_KernelEnforceRefusedWhereItCannotBeHonoured(t *testing.T) {
	pool := uuid.New()
	cases := []struct {
		name    string
		edit    func(*Server, *types.AgentRun)
		refused bool
	}{
		{"k8s CC1 with both switches", func(*Server, *types.AgentRun) {}, false},
		{"CC2", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = types.CC2 }, true},
		{"CC3", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = types.CC3 }, true},
		{"Linux VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineLinuxVM }, true},
		{"macOS VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineMacOSVM }, true},
		{"Windows VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineWindowsVM }, true},
		{"Docker executor", func(s *Server, _ *types.AgentRun) { s.cfg.RunnerTarget = "docker" }, true},
		{"enforce switch off", func(s *Server, _ *types.AgentRun) { s.cfg.KernelEnforceK8s = false }, true},
		{"no Kubernetes sensor", func(s *Server, _ *types.AgentRun) { s.cfg.GroundtruthK8sSensor = false }, true},
		{"runner pool", func(_ *Server, r *types.AgentRun) { r.RunnerPoolID = &pool }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rn := &killRaceRunner{fakeRunner: &fakeRunner{}}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			srv.cfg.RunnerTarget, srv.cfg.KernelEnforceK8s, srv.cfg.GroundtruthK8sSensor = "k8s", true, true
			run.ConfinementClass = types.CC1
			tc.edit(srv, &run)
			st.mu.Lock()
			st.run.ConfinementClass, st.run.MachineKind, st.run.RunnerPoolID = run.ConfinementClass, run.MachineKind, run.RunnerPoolID
			st.mu.Unlock()
			rn.onCreate = func() { // end the dispatch at create
				st.mu.Lock()
				st.state = types.RunKilled
				st.mu.Unlock()
			}
			srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
				RunToken: "run-token", Image: "wardyn/claude-code:latest",
				Policy: types.RunPolicySpec{MinConfinementClass: run.ConfinementClass, Kernel: &types.KernelControls{Enforce: types.KernelEnforceOn}},
			})
			rn.fakeRunner.mu.Lock()
			creates, spec := rn.createCalls, rn.lastSpec
			rn.fakeRunner.mu.Unlock()
			refusedRow := false
			for _, ev := range audit.snapshot() {
				var d map[string]any
				_ = json.Unmarshal(ev.Data, &d)
				if ev.Action == "run.dispatch" && ev.Outcome == "failure" && d["reason"] == reasonKernelEnforceRefused {
					refusedRow = true
				}
			}
			if tc.refused {
				if creates != 0 || !refusedRow {
					t.Errorf("creates = %d, refusal row = %v; want 0 and a kernel_enforce_refused row", creates, refusedRow)
				}
				return
			}
			if creates != 1 || !spec.KernelEnforce || refusedRow {
				t.Errorf("creates = %d, spec.KernelEnforce = %v, refusal row = %v; want 1, true, none", creates, spec.KernelEnforce, refusedRow)
			}
		})
	}
}

// A run that does not ask is never refused for it, and its spec does not carry it.
func TestKernelEnforceRefusal_NotAskedNeverRefuses(t *testing.T) {
	s := &Server{}
	for _, k := range []*types.KernelControls{nil, {}, {Enforce: types.KernelEnforceOff}} {
		if why := s.kernelEnforceRefusal(types.AgentRun{ConfinementClass: types.CC3}, types.RunPolicySpec{Kernel: k}); why != "" {
			t.Errorf("kernel %+v: refused %q", k, why)
		}
	}
}

// Every value the refusal reads, one at a time from a run that qualifies: the class (each named class, empty and an
// unknown one), every machine kind, the executor, both switches, and a runner or runner pool.
func TestKernelEnforceRefusal_EveryValue(t *testing.T) {
	rid, pool := uuid.New(), uuid.New()
	on := types.RunPolicySpec{Kernel: &types.KernelControls{Enforce: types.KernelEnforceOn}}
	cases := []struct {
		name    string
		edit    func(*Server, *types.AgentRun)
		refused bool
	}{
		{"k8s CC1 container", func(*Server, *types.AgentRun) {}, false},
		{"CC2", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = types.CC2 }, true},
		{"CC3", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = types.CC3 }, true},
		{"empty class", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = "" }, true},
		{"unknown class", func(_ *Server, r *types.AgentRun) { r.ConfinementClass = "CC9" }, true},
		{"Linux VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineLinuxVM }, true},
		{"macOS VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineMacOSVM }, true},
		{"Windows VM", func(_ *Server, r *types.AgentRun) { r.MachineKind = types.MachineWindowsVM }, true},
		{"empty machine kind", func(_ *Server, r *types.AgentRun) { r.MachineKind = "" }, false},
		{"Docker executor", func(s *Server, _ *types.AgentRun) { s.cfg.RunnerTarget = "docker" }, true},
		{"no executor named", func(s *Server, _ *types.AgentRun) { s.cfg.RunnerTarget = "" }, true},
		{"enforce switch off", func(s *Server, _ *types.AgentRun) { s.cfg.KernelEnforceK8s = false }, true},
		{"no Kubernetes sensor", func(s *Server, _ *types.AgentRun) { s.cfg.GroundtruthK8sSensor = false }, true},
		{"runner", func(_ *Server, r *types.AgentRun) { r.RunnerID = &rid }, true},
		{"runner pool", func(_ *Server, r *types.AgentRun) { r.RunnerPoolID = &pool }, true},
		{"run inputs", func(_ *Server, r *types.AgentRun) { r.InputCount = 2 }, true},
		{"no run inputs", func(_ *Server, r *types.AgentRun) { r.InputCount = 0 }, false},
	}
	for _, tc := range cases {
		s := &Server{}
		s.cfg.RunnerTarget, s.cfg.KernelEnforceK8s, s.cfg.GroundtruthK8sSensor = "k8s", true, true
		run := types.AgentRun{ConfinementClass: types.CC1, MachineKind: types.MachineContainer}
		tc.edit(s, &run)
		if why := s.kernelEnforceRefusal(run, on); (why != "") != tc.refused {
			t.Errorf("%s: refusal %q, want refused = %v", tc.name, why, tc.refused)
		}
	}
}

// The run's sandbox spec record carries kernel.enforce: on; a run that has it never moves (move_kernel_enforce); and
// its agent's exit 99, on such a run only, is recorded as the policy lost (kernel_enforce_lost).
func TestKernelEnforce_RecordMoveAndLoss(t *testing.T) {
	if rec := runSandboxSpecFor(runner.SandboxSpec{KernelEnforce: true}, nil, nil, runAgentPolicy{}); !rec.KernelEnforce {
		t.Error("the sandbox spec record dropped kernel.enforce")
	}
	_, refusal, err := (&Server{}).moveCapsRefusal(context.Background(), types.AgentRun{}, runSandboxSpecRecord{KernelEnforce: true}, moveDest{})
	if err != nil || refusal == nil || refusal.reason != reasonMoveKernelEnforce {
		t.Errorf("move of an enforced run: refusal %v, err %v; want %s", refusal, err, reasonMoveKernelEnforce)
	}

	f := newKnownSecretFixture(t)
	f.srv.cfg.Store = &sandboxSpecStore{proxyConfigStore: f.ps, specs: map[uuid.UUID][]byte{}}
	enforced, plain := uuid.New(), uuid.New()
	for id, on := range map[uuid.UUID]bool{enforced: true, plain: false} {
		if err := f.srv.storeRunSandboxSpec(context.Background(), id, runSandboxSpecRecord{KernelEnforce: on}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		run  uuid.UUID
		exit int
		lost bool
	}{{enforced, 99, true}, {enforced, 1, false}, {plain, 99, false}, {uuid.New(), 99, false}} {
		data := f.srv.withKernelEnforceLost(context.Background(), tc.run, map[string]any{"exit_code": tc.exit})
		if (data["reason"] == reasonKernelEnforceLost) != tc.lost {
			t.Errorf("exit %d on run %v: data %v, want lost = %v", tc.exit, tc.run, data, tc.lost)
		}
	}
}

// inputCountStore answers a run's input count with n, or with err.
type inputCountStore struct {
	*dispatchTestStore
	store.RunInputStore
	n   int
	err error
}

func (f inputCountStore) RunInputCount(context.Context, uuid.UUID) (int, error) { return f.n, f.err }

// A kernel.enforce: on run with inputs, or whose input count cannot be read, is refused at dispatch with a
// kernel_enforce_refused row before the sandbox is created; one without inputs, and a run that does not ask, are not
// refused for them, and the latter never reads the count.
func TestDispatch_KernelEnforceRefusedForRunInputs(t *testing.T) {
	on := &types.KernelControls{Enforce: types.KernelEnforceOn}
	for _, tc := range []struct {
		name    string
		kernel  *types.KernelControls
		n       int
		err     error
		refused bool
	}{
		{"inputs", on, 2, nil, true},
		{"no inputs", on, 0, nil, false},
		{"count unreadable", on, 0, errors.New("db down"), true},
		{"not asked, inputs", nil, 2, nil, false},
		{"not asked, count unreadable", nil, 0, errors.New("db down"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunPending)
			srv.cfg.RunnerTarget, srv.cfg.KernelEnforceK8s, srv.cfg.GroundtruthK8sSensor = "k8s", true, true
			srv.cfg.Store = inputCountStore{dispatchTestStore: st, n: tc.n, err: tc.err}
			p := dispatchParams{Policy: types.RunPolicySpec{Kernel: tc.kernel}}
			if got := srv.kernelEnforceRefused(context.Background(), run, p); got != tc.refused {
				t.Fatalf("refused = %v, want %v", got, tc.refused)
			}
			row := false
			for _, ev := range audit.snapshot() {
				var d map[string]any
				_ = json.Unmarshal(ev.Data, &d)
				row = row || ev.Action == "run.dispatch" && d["reason"] == reasonKernelEnforceRefused
			}
			if row != tc.refused {
				t.Errorf("kernel_enforce_refused row = %v, want %v", row, tc.refused)
			}
		})
	}
}

// The two refusals about the deployment name the substrate, never an "executor", and are pinned word for word.
func TestKernelEnforceRefusal_SubstrateSentences(t *testing.T) {
	on := types.RunPolicySpec{Kernel: &types.KernelControls{Enforce: types.KernelEnforceOn}}
	run := types.AgentRun{ConfinementClass: types.CC1, MachineKind: types.MachineContainer}
	cases := []struct {
		name string
		edit func(*Server)
		want string
	}{
		{"switches", func(s *Server) { s.cfg.KernelEnforceK8s = false },
			"kernel.enforce: on needs the Kubernetes substrate's switch (WARDYN_K8S_KERNEL_ENFORCE) and the Kubernetes ground-truth sensor, and this deployment has not both."},
		{"substrate", func(s *Server) { s.cfg.RunnerTarget = "docker" },
			"kernel.enforce: on runs only on the Kubernetes substrate, and this server's substrate is not one."},
	}
	for _, tc := range cases {
		s := &Server{}
		s.cfg.RunnerTarget, s.cfg.KernelEnforceK8s, s.cfg.GroundtruthK8sSensor = "k8s", true, true
		tc.edit(s)
		if got := s.kernelEnforceRefusal(run, on); got != tc.want {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
}
