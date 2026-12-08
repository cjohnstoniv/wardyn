// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// strongestFold is a create fold for a pooled container run on one runner offering CC1 and CC2, under an
// organisation default barrier of CC1, asking reqCC, with strongest_offered set when on.
func strongestFold(reqCC types.ConfinementClass, on bool) *runFold {
	return &runFold{
		mode: foldCreate, w: httptest.NewRecorder(),
		r:       httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx),
		req:     &createRunRequest{ConfinementClass: string(reqCC)},
		reqCC:   reqCC,
		spec:    types.RunPolicySpec{MinConfinementClass: types.CC1, DataOut: types.TransferBlocked},
		ceiling: governanceCeiling{Limits: types.GovernanceLimits{ConfinementFloors: &types.ConfinementFloors{StrongestOffered: on}}},
		place: runPlacement{
			pooled: true, placement: types.PlacementLocal, orgBarrier: types.CC1,
			row:      types.RunnerPool{Name: "Laptops", Scope: types.RunnerPoolOrganization},
			eligible: []poolTarget{{id: "laptop", executor: "laptop", facts: classes(types.CC1, types.CC2)}},
		},
	}
}

// confinedStrongest runs the create fold's confinement step on f and returns the class, its source and the names
// run.create records in confinement_raised_by.
func confinedStrongest(t *testing.T, f *runFold) (types.ConfinementClass, runnerpool.BarrierDefaultSource, any) {
	t.Helper()
	if !capsServer(nil).stepConfinement(f, &foldRecorder{}) {
		t.Fatalf("refused: %s", f.w.(*httptest.ResponseRecorder).Body.String())
	}
	data := map[string]any{}
	stampConfinementRaisedBy(data, f.confinementStrongest.by(nil))
	return f.enforced, f.confinementDefault, data["confinement_raised_by"]
}

// TestStrongestOfferedBeatsOrgDefault: strongest_offered takes CC2 over the organisation's CC1 default, chosen by
// the server, and run.create names strongest_offered.
func TestStrongestOfferedBeatsOrgDefault(t *testing.T) {
	class, source, by := confinedStrongest(t, strongestFold("", true))
	if got, _ := by.([]string); class != types.CC2 || source != runnerpool.BarrierDefaultServer || !slices.Equal(got, []string{"strongest_offered"}) {
		t.Errorf("class %q from %q raised by %v; want CC2 from server raised by [strongest_offered]", class, source, by)
	}
}

// TestStrongestOfferedRaisesRequest: a request for CC1 is raised to CC2, never refused.
func TestStrongestOfferedRaisesRequest(t *testing.T) {
	class, source, by := confinedStrongest(t, strongestFold(types.CC1, true))
	if got, _ := by.([]string); class != types.CC2 || source != "" || !slices.Equal(got, []string{"strongest_offered"}) {
		t.Errorf("class %q from %q raised by %v; want a requested CC2 raised by [strongest_offered]", class, source, by)
	}
}

// TestStrongestOfferedOffUnchanged: without the setting, the organisation's default still wins and nothing is named.
func TestStrongestOfferedOffUnchanged(t *testing.T) {
	class, source, by := confinedStrongest(t, strongestFold("", false))
	if class != types.CC1 || source != runnerpool.BarrierDefaultOrganisation || by != nil {
		t.Errorf("class %q from %q raised by %v; want the organisation's CC1, raised by none", class, source, by)
	}
}

// TestStrongestOfferedPerTarget: on runners offering [CC1] and [CC1, CC3], each is eligible at its own strongest
// class; the run's class is the strongest any eligible target offers, and the deterministic selection binds only a
// target that offers it.
func TestStrongestOfferedPerTarget(t *testing.T) {
	plain := target("plain", false, true, 1000, 1024, types.CC1)
	kata := target("kata", false, true, 1000, 1024, types.CC1, types.CC3)
	d := demand(types.CC1, "", 0, 0)
	d.orgBarrier, d.raise.on = types.CC1, true
	got, reason := eligibleTargets([]poolTarget{plain, kata}, d)
	if !slices.Equal(ids(got), []string{"plain", "kata"}) {
		t.Fatalf("eligible %v (%q), want both, each at its own strongest", ids(got), reason)
	}
	place := runPlacement{pooled: true, placement: types.PlacementLocal, orgBarrier: types.CC1, strongest: true, eligible: got,
		row: types.RunnerPool{Name: "Mixed", Scope: types.RunnerPoolOrganization}}
	w := httptest.NewRecorder()
	class, _, strongest, ok := capsServer(nil).resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, uuid.Nil,
		types.RunPolicySpec{MinConfinementClass: types.CC1}, "", composer.Baseline{}, place)
	if !ok || class != types.CC3 || !strongest {
		t.Fatalf("class %q raised %v ok %v (%s); want CC3 raised by strongest_offered", class, strongest, ok, w.Body.String())
	}
	for range 8 {
		if b, ref := place.bind(uuid.New(), class, ""); ref != nil || b.executor != "kata" {
			t.Errorf("bind = %+v, %+v; want the target that offers CC3", b, ref)
		}
	}

	// Each target is judged at the class it raises the run to there: a run with inputs, which stage through an
	// exec, is refused a target whose strongest class runs exec-less, and kept on it when the pool allows only CC1.
	krun := target("krun", false, true, 1000, 1024, types.CC1, types.CC3)
	krun.facts.ExecLessClasses, krun.facts.StagesInputs, plain.facts.StagesInputs = []types.ConfinementClass{types.CC3}, true, true
	d.inputs = true
	if got, _ := eligibleTargets([]poolTarget{plain, krun}, d); !slices.Equal(ids(got), []string{"plain"}) {
		t.Errorf("with inputs: eligible %v, want plain alone (krun is raised to its exec-less CC3)", ids(got))
	}
	d.raise.limits = &types.RunnerPoolLimits{Barriers: []types.ConfinementClass{types.CC1}}
	if got, _ := eligibleTargets([]poolTarget{plain, krun}, d); !slices.Equal(ids(got), []string{"plain", "krun"}) {
		t.Errorf("with inputs in a CC1 pool: eligible %v, want both at CC1", ids(got))
	}
}

// TestStrongestOfferedPoolBarriers: a VM under strongest_offered in a pool that allows CC1 and CC2 is raised to the
// strongest of those its runner offers, never to its own boundary's CC3, which the pool would refuse.
func TestStrongestOfferedPoolBarriers(t *testing.T) {
	f := strongestFold("", true)
	f.req.MachineKind = string(types.MachineLinuxVM)
	f.place.row.Limits = &types.RunnerPoolLimits{Barriers: []types.ConfinementClass{types.CC1, types.CC2}}
	class, source, by := confinedStrongest(t, f)
	if got, _ := by.([]string); class != types.CC2 || source != runnerpool.BarrierDefaultServer || !slices.Equal(got, []string{"strongest_offered"}) {
		t.Errorf("class %q from %q raised by %v; want CC2 from server raised by [strongest_offered]", class, source, by)
	}
}

// TestStrongestOfferedInteractiveExecLess: an interactive run is raised to the strongest class with a shell, CC2,
// never to the runner's exec-less CC3.
func TestStrongestOfferedInteractiveExecLess(t *testing.T) {
	f := strongestFold("", true)
	f.req.Interactive = true
	f.place.eligible[0].facts = runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3},
		ExecLessClasses: []types.ConfinementClass{types.CC3}}
	if class, _, _ := confinedStrongest(t, f); class != types.CC2 {
		t.Errorf("class %q, want CC2, the strongest class with a shell", class)
	}
}

// TestRaiseToStrongest: off, or with no class, nothing is raised; a VM is raised to its own boundary's CC3 where the
// pool allows it, else as a container is; a container to the strongest class offered at or above its own that the
// pool allows and, for an interactive run, that has a shell, else it keeps its class.
func TestRaiseToStrongest(t *testing.T) {
	offered := []types.ConfinementClass{types.CC1, types.CC2}
	kata := []types.ConfinementClass{types.CC1, types.CC3}
	execLess := []types.ConfinementClass{types.CC3}
	upToCC2 := &types.RunnerPoolLimits{Barriers: offered}
	for _, tc := range []struct {
		name    string
		class   types.ConfinementClass
		offered []types.ConfinementClass
		r       strongestRaise
		want    types.ConfinementClass
		raised  bool
	}{
		{"off", types.CC1, offered, strongestRaise{}, types.CC1, false},
		{"no class", "", offered, strongestRaise{on: true}, "", false},
		{"a container at CC1", types.CC1, offered, strongestRaise{on: true}, types.CC2, true},
		{"a container at CC2", types.CC2, offered, strongestRaise{on: true}, types.CC2, false},
		{"a VM at CC1", types.CC1, offered, strongestRaise{on: true, vm: true}, types.CC3, true},
		{"a VM at CC3", types.CC3, offered, strongestRaise{on: true, vm: true}, types.CC3, false},
		{"a VM in a pool up to CC2", types.CC1, offered, strongestRaise{on: true, vm: true, limits: upToCC2}, types.CC2, true},
		{"a container in a pool up to CC2", types.CC1, kata, strongestRaise{on: true, limits: upToCC2}, types.CC1, false},
		{"an interactive run, CC3 exec-less", types.CC1, kata, strongestRaise{on: true, interactive: true}, types.CC1, false},
		{"an interactive run asked the exec-less CC3", types.CC3, kata, strongestRaise{on: true, interactive: true}, types.CC3, false},
		{"a batch run, CC3 exec-less", types.CC1, kata, strongestRaise{on: true}, types.CC3, true},
	} {
		if got, raised := raiseToStrongest(tc.class, tc.offered, execLess, tc.r); got != tc.want || raised != tc.raised {
			t.Errorf("%s: %q raised %v, want %q raised %v", tc.name, got, raised, tc.want, tc.raised)
		}
	}
}
