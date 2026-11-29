// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var gpuRestricted = map[string]map[string]bool{capFeature: {featureGPU: true}}

var nvidiaOnCC1 = map[types.ConfinementClass][]types.GPUKind{types.CC1: {types.GPUNvidia}}

func gpuAllow() types.CapabilityGrant {
	return grant(types.CapabilitySubjectAll, "", capFeature, featureGPU, types.CapabilityAllow)
}

// gpuPlace is a pooled plan bound for remote-hosted runners in the pool "Organization", holding the named targets:
// "docker" hands nvidia to CC1, "k8s" hands no GPU, and "runner" is a registered runner whose facts claim nvidia,
// which the step never keeps: no runner is given a GPU.
func gpuPlace(names ...string) runPlacement {
	id := uuid.New()
	targets := map[string]poolTarget{
		"docker": {id: "docker", executor: "docker", facts: runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2}, GPU: nvidiaOnCC1}},
		"k8s":    {id: "k8s", executor: "k8s", facts: runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2}}},
		"runner": {id: id.String(), runnerID: &id, facts: runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1}, GPU: nvidiaOnCC1}},
	}
	p := runPlacement{pooled: true, placement: types.PlacementRemote, pool: types.ResolvedRunnerPool{Name: "Organization"}}
	for _, n := range names {
		p.eligible = append(p.eligible, targets[n])
	}
	return p
}

func eligibleIDs(p runPlacement) []string {
	var out []string
	for _, tg := range p.eligible {
		out = append(out, tg.id)
	}
	return out
}

// gpuStepCase is one stepGPU call: the request, the caller's grants and the plan; the zero place is an unpooled run.
type gpuStepCase struct {
	req      createRunRequest
	grants   []types.CapabilityGrant
	place    runPlacement
	mode     foldMode
	enforced types.ConfinementClass
}

// runStepGPU runs stepGPU as a member under the restricted gpu value and returns what it wrote.
func runStepGPU(t *testing.T, tc gpuStepCase) (admitted bool, w *httptest.ResponseRecorder, f *runFold, cs *capStore) {
	t.Helper()
	cs = &capStore{grants: tc.grants, restricted: gpuRestricted}
	srv := capServer(cs)
	srv.cfg.Audit = &recRecorder{}
	srv.cfg.Now = time.Now
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(memberCtx([]string{"eng"}))
	w = httptest.NewRecorder()
	if tc.mode == 0 {
		tc.mode = foldCreate
	}
	if tc.enforced == "" {
		tc.enforced = types.CC1
	}
	f = &runFold{mode: tc.mode, w: w, r: r, req: &tc.req, enforced: tc.enforced, place: tc.place}
	return srv.stepGPU(f, nil), w, f, cs
}

func wantGPURefusal(t *testing.T, admitted bool, w *httptest.ResponseRecorder, status int, reason, field string) errorBody {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	if admitted || w.Code != status || body.Reason != reason || body.Field != field {
		t.Fatalf("admitted %v, %d %s; want refused %d reason %q field %q", admitted, w.Code, w.Body.String(), status, reason, field)
	}
	return body
}

func TestStepGPU_NoAskIsUntouched(t *testing.T) {
	admitted, w, f, cs := runStepGPU(t, gpuStepCase{req: createRunRequest{}, place: gpuPlace("docker", "k8s", "runner")})
	if !admitted || w.Body.Len() != 0 {
		t.Fatalf("no gpu asked: admitted %v body %q, want a quiet pass", admitted, w.Body.String())
	}
	if cs.fullTableReads != 0 || cs.groupDenyReads != 0 {
		t.Errorf("a run with no gpu read the capability grants (%d, %d)", cs.fullTableReads, cs.groupDenyReads)
	}
	if len(f.place.eligible) != 3 {
		t.Errorf("a run with no gpu had its targets narrowed to %v", eligibleIDs(f.place))
	}
}

func TestStepGPU_UnknownKindIs400(t *testing.T) {
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "cuda"}, grants: []types.CapabilityGrant{gpuAllow()}, place: gpuPlace("docker")})
	wantGPURefusal(t, admitted, w, http.StatusBadRequest, "gpu_unknown", "")
}

func TestStepGPU_NotGrantedIs403(t *testing.T) {
	deny := grant(types.CapabilitySubjectUser, capSub, capFeature, featureGPU, types.CapabilityDeny)
	for name, grants := range map[string][]types.CapabilityGrant{
		"no grant":                nil,
		"a deny and an allow":     {gpuAllow(), deny},
		"a * allow grants nobody": {grant(types.CapabilitySubjectAll, "", capFeature, capWildcard, types.CapabilityAllow)},
	} {
		t.Run(name, func(t *testing.T) {
			admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: grants, place: gpuPlace("docker")})
			body := wantGPURefusal(t, admitted, w, http.StatusForbidden, "capability_feature", "")
			if body.Feature != featureGPU {
				t.Errorf("feature = %q, want %q", body.Feature, featureGPU)
			}
		})
	}
}

// Every door answers alike: the step keeps only the target that offers the GPU. It fails if the step keeps a target
// that offers no GPU.
func TestStepGPU_KeepsOnlyTheOfferingExecutor(t *testing.T) {
	for name, mode := range map[string]foldMode{"create": foldCreate, "preflight": foldPreflight, "preview": foldPreview} {
		t.Run(name, func(t *testing.T) {
			admitted, w, f, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}, place: gpuPlace("k8s", "docker", "runner"), mode: mode})
			if !admitted || w.Body.Len() != 0 {
				t.Fatalf("admitted %v, %d %s", admitted, w.Code, w.Body.String())
			}
			if got := eligibleIDs(f.place); !slices.Equal(got, []string{"docker"}) {
				t.Fatalf("kept %v, want only docker", got)
			}
			b, refusal := f.place.bind(uuid.New(), types.CC1, "")
			if refusal != nil || b.executor != "docker" || b.runnerID != nil {
				t.Errorf("bind = %+v, %v; want executor docker and no runner", b, refusal)
			}
		})
	}
}

// The runner's facts claim the kind, so this fails if the step's runnerID check is dropped.
func TestStepGPU_RegisteredRunnerIsNeverKept(t *testing.T) {
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}, place: gpuPlace("runner")})
	body := wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	if want := fmt.Sprintf(gpuNotOffered, "Organization", "nvidia", "CC1"); body.Error != want {
		t.Errorf("error = %q, want %q", body.Error, want)
	}
}

// A full GPU executor is not a refusal: the run waits as any full pool does, and the non-GPU executor with room is
// never a way around it. It fails if the step refuses on full targets or keeps the one with room.
func TestStepGPU_AFullGPUExecutorWaits(t *testing.T) {
	p := gpuPlace("docker", "k8s")
	p.eligible[0].full = true // the GPU executor is full; k8s has room but offers no GPU
	p.waitsForRoom = true
	admitted, w, f, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}, place: p})
	if !admitted || w.Body.Len() != 0 {
		t.Fatalf("a full GPU executor was refused: admitted %v, %d %s", admitted, w.Code, w.Body.String())
	}
	if got := eligibleIDs(f.place); !slices.Equal(got, []string{"docker"}) {
		t.Fatalf("kept %v, want only the full docker executor", got)
	}
	if !f.place.runnersFull || !f.place.waitsForRoom {
		t.Errorf("runnersFull %v waitsForRoom %v, want both: the run waits for the GPU executor", f.place.runnersFull, f.place.waitsForRoom)
	}
}

// keepGPUExecutors runs before the kind preference and the room selection: the free runner of the person's and the
// executor with room and no GPU are gone from the kinds, a full GPU executor stays, and what a GPU run cannot use
// is left alone for stepGPU to refuse.
func TestKeepGPUExecutors(t *testing.T) {
	kinds := func(names ...string) map[types.Placement][]poolTarget {
		out := map[types.Placement][]poolTarget{}
		for _, tg := range gpuPlace(names...).eligible {
			out[tg.placement()] = append(out[tg.placement()], tg)
		}
		return out
	}
	// gpuPlace's registered runner has its own id as its target id: it is named "runner" here.
	ids := func(ts []poolTarget) []string {
		var out []string
		for _, tg := range ts {
			if tg.runnerID != nil {
				out = append(out, "runner")
				continue
			}
			out = append(out, tg.id)
		}
		return out
	}
	for name, tc := range map[string]struct {
		req        createRunRequest
		kinds      map[types.Placement][]poolTarget
		wantLocal  []string
		wantRemote []string
	}{
		"auto: the free runner and the CPU executor are dropped": {createRunRequest{GPU: "nvidia"}, kinds("runner", "k8s", "docker"), nil, []string{"docker"}},
		"the GPU executor is full: it is still the only one kept": {createRunRequest{GPU: "nvidia"}, func() map[types.Placement][]poolTarget {
			k := kinds("runner", "k8s", "docker")
			k[types.PlacementRemote][1].full = true
			return k
		}(), nil, []string{"docker"}},
		"no GPU asked":                     {createRunRequest{}, kinds("runner", "k8s", "docker"), []string{"runner"}, []string{"k8s", "docker"}},
		"an unknown kind is stepGPU's 400": {createRunRequest{GPU: "cuda"}, kinds("runner", "k8s", "docker"), []string{"runner"}, []string{"k8s", "docker"}},
		"the person's own runner asked":    {createRunRequest{GPU: "nvidia", Placement: types.PlacementLocal}, kinds("runner", "k8s", "docker"), []string{"runner"}, []string{"k8s", "docker"}},
		"no executor offers it":            {createRunRequest{GPU: "nvidia"}, kinds("runner", "k8s"), []string{"runner"}, []string{"k8s"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := placementInput{req: &tc.req}
			keepGPUExecutors(f, tc.kinds)
			if got := ids(tc.kinds[types.PlacementLocal]); !slices.Equal(got, tc.wantLocal) {
				t.Errorf("local kept %v, want %v", got, tc.wantLocal)
			}
			if got := ids(tc.kinds[types.PlacementRemote]); !slices.Equal(got, tc.wantRemote) {
				t.Errorf("remote kept %v, want %v", got, tc.wantRemote)
			}
		})
	}
}

func TestStepGPU_KindNotOfferedForClassIs422(t *testing.T) {
	grants := []types.CapabilityGrant{gpuAllow()}
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: grants, place: gpuPlace("docker", "k8s"), enforced: types.CC2})
	wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	admitted, w, _, _ = runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "render"}, grants: grants, place: gpuPlace("docker", "k8s")})
	wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
}

func TestStepGPU_VMIsRefused(t *testing.T) {
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia", MachineKind: "linux_vm"}, grants: []types.CapabilityGrant{gpuAllow()}, place: gpuPlace("docker")})
	body := wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	if body.Error != gpuNotAContainer {
		t.Errorf("error = %q, want the not-a-container sentence", body.Error)
	}
}

func TestStepGPU_OwnRunnerPlacementIsRefused(t *testing.T) {
	p := gpuPlace("runner")
	p.placement = types.PlacementLocal
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}, place: p})
	body := wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	if body.Error != gpuNotOnRunner {
		t.Errorf("error = %q, want the not-on-a-runner sentence", body.Error)
	}
}

func TestStepGPU_KubernetesOnlyRefuses(t *testing.T) {
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}, place: gpuPlace("k8s")})
	body := wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	if !strings.Contains(body.Error, "offers the nvidia GPU to a CC1 run") {
		t.Errorf("error = %q, want the not-offered sentence", body.Error)
	}
}

func TestStepGPU_UnpooledIs422(t *testing.T) {
	admitted, w, _, _ := runStepGPU(t, gpuStepCase{req: createRunRequest{GPU: "nvidia"}, grants: []types.CapabilityGrant{gpuAllow()}})
	body := wantGPURefusal(t, admitted, w, http.StatusUnprocessableEntity, "placement_capability", "gpu")
	if body.Error != gpuNotPlaced {
		t.Errorf("error = %q, want the not-placed sentence", body.Error)
	}
}

func TestStepGPU_RefusalsGiveAWayForward(t *testing.T) {
	for name, msg := range map[string]string{
		"not granted": gpuNotGranted, "not a container": gpuNotAContainer, "not placed": gpuNotPlaced,
		"not on a runner": gpuNotOnRunner, "not offered": gpuNotOffered,
	} {
		if !strings.HasSuffix(msg, "without a GPU.") || strings.Contains(msg, "in this release") {
			t.Errorf("%s sentence %q must end \"without a GPU.\" and promise no release", name, msg)
		}
	}
}

// The granted path is TestPG_GPURunLandsOnTheExecutorThatOffersIt's, where a pool places the run.
func TestStepGPU_RefusedWithoutTheGrantLeavesNoRow(t *testing.T) {
	const body = `"shape":"application","experience":"interactive",` + noRepos + `,"startup":{"kind":"command","command":"npm run dev"},` +
		`"inline_policy":{"ui_apps":[{"name":"web","port":3000}]},"gpu":"nvidia"`
	c := assignedStore(limitsProfile("open", types.GovernanceLimits{}))
	c.restricted = gpuRestricted
	srv, st, _ := govEscapeFixture(t, c)
	srv.cfg.Runner = &fakeRunner{}
	w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", govSession(t, "sub-walled", []string{"eng"}, false), modeBody(body))
	if w.Code != http.StatusForbidden || errorReason(w) != "capability_feature" {
		t.Fatalf("create = %d %s, want 403 capability_feature", w.Code, w.Body.String())
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.runs) != 0 {
		t.Errorf("a refused GPU run left %d rows", len(st.runs))
	}
}

func TestFeatureValuesListGPU(t *testing.T) {
	if got, err := canonicalGrantValue(capFeature, featureGPU); err != nil || got != featureGPU {
		t.Errorf("canonicalGrantValue(feature, gpu) = %q, %v; want gpu", got, err)
	}
}
