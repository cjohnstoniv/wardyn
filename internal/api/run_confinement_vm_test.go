// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestVMClass: a VM meets a class its target's runtimes do not offer with its own boundary, recorded CC3; a class
// they offer, no class, and any container run are left as they are.
func TestVMClass(t *testing.T) {
	cc1 := []types.ConfinementClass{types.CC1}
	for _, tc := range []struct {
		name  string
		class types.ConfinementClass
		vm    bool
		want  types.ConfinementClass
	}{
		{"a VM asked CC3", types.CC3, true, types.CC3},
		{"a VM asked CC2", types.CC2, true, types.CC3},
		{"a VM asked CC1", types.CC1, true, types.CC1},
		{"a VM asked nothing", "", true, ""},
		{"a container asked CC3", types.CC3, false, types.CC3},
	} {
		if got := vmClass(cc1, tc.class, tc.vm); got != tc.want {
			t.Errorf("%s on [CC1]: vmClass = %q, want %q", tc.name, got, tc.want)
		}
	}
	if classEnforced(cc1, vmClass(cc1, types.CC3, false), false) {
		t.Error("a container asked CC3 on [CC1] is enforced; want it refused")
	}
}

// TestClassEnforcedVM: CC3 is enforced for a VM on any target; any other class only where the runtimes offer it.
func TestClassEnforcedVM(t *testing.T) {
	cc1 := []types.ConfinementClass{types.CC1}
	for _, tc := range []struct {
		class types.ConfinementClass
		vm    bool
		want  bool
	}{
		{types.CC3, true, true}, {types.CC2, true, false}, {types.CC1, true, true},
		{types.CC3, false, false}, {types.CC1, false, true},
	} {
		if got := classEnforced(cc1, tc.class, tc.vm); got != tc.want {
			t.Errorf("classEnforced([CC1], %s, vm=%v) = %v, want %v", tc.class, tc.vm, got, tc.want)
		}
	}
}

// TestLaunchClass: a VM recorded CC3 by its own boundary launches at the strongest class its target offers; a class
// the target offers, a container run and an unreadable target keep the recorded class.
func TestLaunchClass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes []types.ConfinementClass
		class   types.ConfinementClass
		vm      bool
		want    types.ConfinementClass
	}{
		{"a raised VM on [CC1]", []types.ConfinementClass{types.CC1}, types.CC3, true, types.CC1},
		{"a raised VM on [CC1, CC2]", []types.ConfinementClass{types.CC1, types.CC2}, types.CC3, true, types.CC2},
		{"a VM on a Kata runner", []types.ConfinementClass{types.CC1, types.CC3}, types.CC3, true, types.CC3},
		{"a VM at CC1", []types.ConfinementClass{types.CC1, types.CC2}, types.CC1, true, types.CC1},
		{"a container at CC3", []types.ConfinementClass{types.CC1}, types.CC3, false, types.CC3},
		{"a VM whose target cannot be read", nil, types.CC3, true, types.CC3},
	} {
		if got := launchClass(tc.classes, tc.class, tc.vm); got != tc.want {
			t.Errorf("%s: launchClass = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestVMBoundaryCounts: a VM's boundary counts unless its profile sets ignore_vm_boundary; a container's never does.
func TestVMBoundaryCounts(t *testing.T) {
	ignore := governanceCeiling{Limits: types.GovernanceLimits{ConfinementFloors: &types.ConfinementFloors{IgnoreVMBoundary: true}}}
	for _, tc := range []struct {
		kind    string
		ceiling governanceCeiling
		want    bool
	}{
		{"macos_vm", governanceCeiling{}, true}, {"linux_vm", governanceCeiling{}, true}, {"windows_vm", governanceCeiling{}, true},
		{"", governanceCeiling{}, false}, {"container", governanceCeiling{}, false}, {"macos_vm", ignore, false},
	} {
		if got := vmBoundaryCounts(tc.kind, tc.ceiling); got != tc.want {
			t.Errorf("vmBoundaryCounts(%q, ignore=%v) = %v, want %v", tc.kind, tc.ceiling.Limits.ConfinementFloors != nil, got, tc.want)
		}
	}
	if confinementBoundary(types.MachineMacOSVM) != "vm" || confinementBoundary("") != "container" {
		t.Error("confinementBoundary does not name a VM vm and a container container")
	}
}

// vmFloorFold is a create fold for a pooled run of kind on one runner offering only CC1, under a profile whose
// own_image floor is CC3.
func vmFloorFold(kind string, floors types.ConfinementFloors) *runFold {
	floors.OwnImage = types.CC3
	return &runFold{
		mode: foldCreate, w: httptest.NewRecorder(),
		r:       httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx),
		req:     &createRunRequest{Image: "registry.example/team/tool:1", MachineKind: kind},
		spec:    types.RunPolicySpec{MinConfinementClass: types.CC1, DataOut: types.TransferBlocked},
		ceiling: governanceCeiling{Limits: types.GovernanceLimits{ConfinementFloors: &floors}},
		place: runPlacement{
			pooled: true, placement: types.PlacementLocal, row: types.RunnerPool{Name: "Macs", Scope: types.RunnerPoolOrganization},
			eligible: []poolTarget{{id: "mac", executor: "mac", facts: classes(types.CC1)}},
		},
	}
}

// TestMacOSVMMeetsCC3Floor: a pooled macOS VM under an own_image floor of CC3, on a runner offering only CC1,
// binds, is recorded CC3, and its run.create row says its boundary is a VM.
func TestMacOSVMMeetsCC3Floor(t *testing.T) {
	s := capsServer(nil)
	f := vmFloorFold("macos_vm", types.ConfinementFloors{})
	if !s.stepConfinement(f, &foldRecorder{}) {
		t.Fatalf("refused: %s", f.w.(*httptest.ResponseRecorder).Body.String())
	}
	if f.enforced != types.CC3 {
		t.Fatalf("enforced = %q, want CC3", f.enforced)
	}
	if b, ref := f.place.bind(uuid.New(), f.enforced, ""); ref != nil || b.executor != "mac" {
		t.Errorf("bind = %+v, %+v; want the one runner", b, ref)
	}
	data := createRunAuditData(*f.req, nil, f.enforced, f.reqCC, "jti", nil, types.AutonomyResolution{}, false, runProviderChoice{})
	if data["confinement_class"] != types.CC3 || data["confinement_boundary"] != "vm" || data["machine_kind"] != "macos_vm" {
		t.Errorf("run.create data = %v, want CC3, boundary vm and machine_kind macos_vm", data)
	}
}

// TestContainerStillRefusedCC3: the same pooled launch as a container run is refused placement_capability, as is a
// VM under a profile that sets ignore_vm_boundary; unpooled, a container is refused confinement_class_unsupported
// while a VM on the same runner is recorded CC3.
func TestContainerStillRefusedCC3(t *testing.T) {
	s := capsServer(nil)
	for name, f := range map[string]*runFold{
		"a container":                   vmFloorFold("", types.ConfinementFloors{}),
		"a VM under ignore_vm_boundary": vmFloorFold("macos_vm", types.ConfinementFloors{IgnoreVMBoundary: true}),
	} {
		w := f.w.(*httptest.ResponseRecorder)
		if s.stepConfinement(f, &foldRecorder{}) || !strings.Contains(w.Body.String(), "placement_capability") {
			t.Errorf("%s: %d %s, want a placement_capability refusal", name, w.Code, w.Body.String())
		}
	}

	s = capsServer(&fakeRunner{})
	id := installRunner(t, s, true, laptopCaps(types.CC1))
	floor := types.RunPolicySpec{MinConfinementClass: types.CC3}
	w := httptest.NewRecorder()
	if _, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, floor, "", composer.Baseline{}, runPlacement{}); ok ||
		w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "confinement_class_unsupported") {
		t.Errorf("an unpooled container: ok=%v %d %s, want 422 confinement_class_unsupported", ok, w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	if got, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, floor, "", composer.Baseline{}, runPlacement{vm: true}); !ok || got != types.CC3 {
		t.Errorf("an unpooled VM: %q ok=%v %s, want CC3", got, ok, w.Body.String())
	}
}

// TestPreflightNamesBoundary: Review's backend row is satisfied for a VM asked CC3 on a pool offering only CC1 and
// missing for a container, and confinement_boundary names each.
func TestPreflightNamesBoundary(t *testing.T) {
	s := capsServer(nil)
	place := runPlacement{
		pooled: true, row: types.RunnerPool{Scope: types.RunnerPoolOrganization},
		eligible: []poolTarget{{id: "a", facts: classes(types.CC1)}},
		targets:  []poolTarget{{id: "a", facts: classes(types.CC1)}},
	}
	vm := createRunRequest{MachineKind: "linux_vm", ConfinementClass: "CC3"}
	if it := foldedBackendRow(t, s, vm, place, types.CC3); it.Status != "satisfied" {
		t.Errorf("a VM's CC3 row = %+v, want satisfied", it)
	}
	if it := foldedBackendRow(t, s, createRunRequest{ConfinementClass: "CC3"}, place, types.CC3); it.Status != "missing" {
		t.Errorf("a container's CC3 row = %+v, want missing", it)
	}
	for kind, want := range map[string]string{"linux_vm": "vm", "macos_vm": "vm", "": "container", "container": "container"} {
		if got := (preflightResponse{ConfinementBoundary: confinementBoundary(types.MachineKind(kind))}).ConfinementBoundary; got != want {
			t.Errorf("machine_kind %q: confinement_boundary %q, want %q", kind, got, want)
		}
	}
}

// TestUnflooredVMClassUnchanged: a Linux VM with no floor and no request on a runner offering CC1 is recorded CC1,
// exactly as before its boundary counted.
func TestUnflooredVMClassUnchanged(t *testing.T) {
	s := capsServer(&fakeRunner{})
	id := installRunner(t, s, true, laptopCaps(types.CC1))
	w := httptest.NewRecorder()
	got, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, types.RunPolicySpec{MinConfinementClass: types.CC1}, "", composer.Baseline{}, runPlacement{vm: true})
	if !ok || got != types.CC1 {
		t.Errorf("an unfloored VM: %q ok=%v %s, want CC1", got, ok, w.Body.String())
	}
}
