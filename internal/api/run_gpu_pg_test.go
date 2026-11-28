// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_GPURunLandsOnTheExecutorThatOffersIt: through the route, a GPU run is refused until the gpu value is granted
// (a * allow grants nobody), then lands on the one executor of its pool that hands the kind to its class and is
// created there with the GPU. A class or a pool that no member gives it is refused at every door.
func TestPG_GPURunLandsOnTheExecutorThatOffersIt(t *testing.T) {
	e := newPlacementEnv(t)
	ctx := context.Background()
	e.runner.execFacts["alpha"] = runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3},
		GPU: map[types.ConfinementClass][]types.GPUKind{types.CC1: {types.GPUNvidia}}}
	pool := e.createPool("GPU", types.RunnerPoolOrganization)
	e.addExecutors(pool.ID, "alpha", "beta")
	body := func(cc string, id uuid.UUID) string {
		return runBody(`"confinement_class":"` + cc + `","gpu":"nvidia","runner_pool_id":"` + id.String() + `"`)
	}
	grant := func(value string) {
		t.Helper()
		if _, err := e.pg.UpsertCapabilityGrant(ctx, types.CapabilityGrant{SubjectType: types.CapabilitySubjectAll, Capability: capFeature, Value: value, Effect: types.CapabilityAllow}); err != nil {
			t.Fatal(err)
		}
	}
	grant(capWildcard)
	sameEverywhere(t, "a * allow only", e.answers(e.person, body("CC1", pool.ID)), http.StatusForbidden, "capability_feature")
	grant(featureGPU)
	if w := e.call(e.person, http.MethodPost, "/api/v1/runs", body("CC1", pool.ID)); w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if got := e.dispatched(); got.GPU != types.GPUNvidia {
		t.Errorf("dispatched Resources.GPU = %q, want nvidia", got.GPU)
	}
	if calls := e.runner.executorCalls(); len(calls) != 1 || calls[0] != "alpha" {
		t.Fatalf("created on %v, want alpha only", calls)
	}
	for range 8 {
		w := e.call(e.person, http.MethodPost, "/api/v1/runs", body("CC1", pool.ID))
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", w.Code, w.Body)
		}
		var run types.AgentRun
		_ = json.Unmarshal(w.Body.Bytes(), &run)
		if stored, err := e.pg.GetRun(ctx, run.ID); err != nil || stored.RunnerPoolExecutor != "alpha" || stored.GPU != types.GPUNvidia {
			t.Fatalf("stored = executor %q gpu %q (%v), want alpha and nvidia", stored.RunnerPoolExecutor, stored.GPU, err)
		}
	}
	sameEverywhere(t, "a class no member gives the GPU", e.answers(e.person, body("CC2", pool.ID)),
		http.StatusUnprocessableEntity, string(placement.ReasonPlacementCapability))
	noGPU := e.createPool("No GPU", types.RunnerPoolOrganization)
	e.addExecutors(noGPU.ID, "beta")
	sameEverywhere(t, "a pool with no member that gives it", e.answers(e.person, body("CC1", noGPU.ID)),
		http.StatusUnprocessableEntity, string(placement.ReasonPlacementCapability))
}

func gpuOnAlpha(e *placementEnv) {
	e.runner.execFacts["alpha"] = runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3},
		GPU: map[types.ConfinementClass][]types.GPUKind{types.CC1: {types.GPUNvidia}}}
}

// TestPG_GPURunInAMixedPoolSkipsTheFreeRunnerAndTheRoomyCPUExecutor: a pool holding the person's free runner, the
// GPU executor alpha and the CPU-only executor beta, with placement omitted, still sends a GPU run to alpha at
// every door, though the normal selection prefers the free runner. Asking for the person's own runner is refused.
func TestPG_GPURunInAMixedPoolSkipsTheFreeRunnerAndTheRoomyCPUExecutor(t *testing.T) {
	e := newPlacementEnv(t)
	ctx := context.Background()
	gpuOnAlpha(e)
	pool, _ := e.mixedPool("Mixed GPU")
	e.setPeople("beta", everyonePeople)
	if w := e.call(e.person, http.MethodPut, myRemotePath(pool.ID, "beta"), ""); w.Code != http.StatusCreated {
		t.Fatalf("add beta = %d %s", w.Code, w.Body)
	}
	if _, err := e.pg.UpsertCapabilityGrant(ctx, types.CapabilityGrant{SubjectType: types.CapabilitySubjectAll, Capability: capFeature, Value: featureGPU, Effect: types.CapabilityAllow}); err != nil {
		t.Fatal(err)
	}
	body := runBody(`"confinement_class":"CC1","gpu":"nvidia","runner_pool_id":"` + pool.ID.String() + `"`)
	for door, w := range e.answers(e.person, body) {
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Errorf("%s = %d %s, want it admitted", door, w.Code, w.Body)
		}
	}
	for range 4 {
		run, code, why := e.launchStored(body)
		if code != http.StatusCreated || run.RunnerID != nil || run.RunnerPoolExecutor != "alpha" || run.GPU != types.GPUNvidia {
			t.Fatalf("create = %d %s, runner %v executor %q gpu %q; want alpha with the GPU, never the free runner or beta", code, why, run.RunnerID, run.RunnerPoolExecutor, run.GPU)
		}
	}
	if calls := e.runner.executorCalls(); len(calls) == 0 || slices.Contains(calls, "beta") {
		t.Errorf("created on %v, want alpha only", calls)
	}
	own := runBody(`"confinement_class":"CC1","gpu":"nvidia","placement":"local","runner_pool_id":"` + pool.ID.String() + `"`)
	sameEverywhere(t, "the person's own runner", e.answers(e.person, own), http.StatusUnprocessableEntity, string(placement.ReasonPlacementCapability))
}

// TestPG_GPURunWaitsForItsFullExecutor: the pool's cap is spent and beta, a CPU-only executor, sits beside the GPU
// executor alpha. A GPU run waits in the queue and is promoted onto alpha when a place frees, never onto beta; the
// dry door says it waits; no door refuses it.
func TestPG_GPURunWaitsForItsFullExecutor(t *testing.T) {
	e := newQueueEnv(t)
	gpuOnAlpha(e.placementEnv)
	pool := e.cappedPool("Capped GPU", 1)
	e.addExecutors(pool.ID, "beta")
	occupant := e.occupy(pool)
	extra := `,"confinement_class":"CC1","gpu":"nvidia"`
	if w := e.admin(http.MethodPost, "/api/v1/runs/preflight", endBody("background", `"runner_pool_id":"`+pool.ID.String()+`"`+extra)); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"verdict":"waits"`) {
		t.Fatalf("preflight on a full GPU executor = %d %s, want 200 and a wait", w.Code, w.Body)
	}
	queued := e.queuedLaunch(nil, pool, extra)
	e.free(occupant)
	e.eventually("the GPU run starts on alpha", func() bool {
		r := e.run(queued.ID)
		return r.State != types.RunQueued && r.RunnerPoolExecutor == "alpha" && r.GPU == types.GPUNvidia
	})
	if calls := e.runner.executorCalls(); len(calls) != 1 || calls[0] != "alpha" {
		t.Errorf("created on %v, want alpha only", calls)
	}
}
