// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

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
