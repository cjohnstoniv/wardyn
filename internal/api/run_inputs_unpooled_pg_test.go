// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Every launch on a deployment with pools is placed by its pool, and a pool's candidates are judged by placement, so the
// run inputs gate's own refusals (the unpooled disjuncts of runInputsRefusal) are reached only by a run no pool places.
// These tests build that run: a store that cannot hold pools, so poolsPlaceRuns is false and the gate judges the one local
// target itself. The pooled answers are pinned in run_inputs_runner_pg_test.go and run_inputs_pg_test.go.

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// unpooledStore is the Postgres store with its pool catalogue read shadowed by a method of another signature, so it no
// longer satisfies store.RunnerPoolStore and the server places no run by a pool, as on a store that holds none.
type unpooledStore struct{ store.PG }

func (unpooledStore) ListRunnerPoolCatalogue() {}

// An unpooled run is refused by the inputs gate itself, at create and at preflight alike and with the precise inputs
// reason, for an exec-less target that would otherwise stage and for a local substrate that cannot stage; neither leaves a
// run row or binds the input.
func TestRunInputs_UnpooledGateRefusesAtCreateAndPreflight(t *testing.T) {
	for name, tc := range map[string]struct {
		target func(*fakeRunner) runner.Runner
		reason string
	}{
		"an exec-less Docker target": {func(f *fakeRunner) runner.Runner {
			f.capsResolved = map[types.ConfinementClass]string{types.CC1: "oci/krun", types.CC2: "oci/krun", types.CC3: "oci/krun"}
			return dockerNamed{f}
		}, reasonRunInputUnsupported},
		"a local substrate that cannot stage": {func(f *fakeRunner) runner.Runner { return routedTo{f, "localtmux"} }, reasonRunInputsSubstrate},
	} {
		t.Run(name, func(t *testing.T) {
			e := newInputsEnv(t, true)
			id := e.uploaded(nil, "a.bin", []byte("x"))
			e.srv.cfg.Store = unpooledStore{e.pg}
			if e.srv.poolsPlaceRuns() {
				t.Fatal("the server still places runs by a pool")
			}
			e.srv.cfg.Runner = tc.target(e.sr.exitingRunner.fakeRunner)
			body := inputsRunBody + `,"inputs":["` + id.String() + `"]}`
			var first string
			for _, door := range []string{"/api/v1/runs", "/api/v1/runs/preflight"} {
				w := e.admin(http.MethodPost, door, body)
				wantReason(t, w, http.StatusUnprocessableEntity, tc.reason)
				if first == "" {
					first = w.Body.String()
				} else if w.Body.String() != first {
					t.Errorf("%s answered %s, the other door %s", door, w.Body, first)
				}
			}
			if n := e.count(`SELECT count(*) FROM agent_runs`); n != 0 {
				t.Errorf("a refused create left %d run rows", n)
			}
			if n := e.count(`SELECT count(*) FROM run_inputs WHERE run_id IS NOT NULL`); n != 0 {
				t.Errorf("a refused create bound %d inputs", n)
			}
		})
	}
}

// The gate refuses a VM with a task before it asks any placement, whatever the run's placement. At the HTTP doors an
// unpooled VM is answered by the placement capability step first, so this calls the gate with an unpooled placement.
func TestRunInputsRefusal_VMWithATaskIsRefused(t *testing.T) {
	e := newInputsEnv(t, true)
	id := e.uploaded(nil, "a.bin", []byte("x"))
	run := types.AgentRun{CreatedBy: adminTokenPrincipal, ConfinementClass: types.CC2} // the upload above is the admin token's
	for _, kind := range []string{string(types.MachineLinuxVM), string(types.MachineMacOSVM), string(types.MachineWindowsVM)} {
		req := createRunRequest{Agent: types.AssistantHarness, Task: "t", MachineKind: kind, Inputs: []uuid.UUID{id}}
		got := e.srv.runInputsRefusal(context.Background(), req, run, runPlacement{})
		if got == nil || got.status != http.StatusUnprocessableEntity || got.body.Reason != reasonRunInputUnsupported {
			t.Errorf("%s with a task: refusal = %+v, want 422 %s", kind, got, reasonRunInputUnsupported)
		}
	}
	req := createRunRequest{Agent: types.AssistantHarness, Task: "t", Inputs: []uuid.UUID{id}}
	if got := e.srv.runInputsRefusal(context.Background(), req, run, runPlacement{}); got != nil {
		t.Errorf("a container run with a task was refused: %+v", got)
	}
}
