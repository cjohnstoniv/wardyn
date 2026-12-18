// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/runner"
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

// TestVMBoundaryCounts: a VM's boundary counts unless its profile sets ignore_vm_boundary or the deployment sets
// WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY, which also covers a run no profile governs; a container's never does.
func TestVMBoundaryCounts(t *testing.T) {
	ignore := governanceCeiling{Limits: types.GovernanceLimits{ConfinementFloors: &types.ConfinementFloors{IgnoreVMBoundary: true}}}
	for _, tc := range []struct {
		kind    string
		ceiling governanceCeiling
		deploy  bool
		want    bool
	}{
		{"macos_vm", governanceCeiling{}, false, true}, {"linux_vm", governanceCeiling{}, false, true},
		{"windows_vm", governanceCeiling{}, false, true},
		{"", governanceCeiling{}, false, false}, {"container", governanceCeiling{}, false, false}, {"macos_vm", ignore, false, false},
		{"macos_vm", governanceCeiling{}, true, false}, {"linux_vm", ignore, true, false},
	} {
		if got := vmBoundaryCounts(tc.kind, tc.ceiling, tc.deploy); got != tc.want {
			t.Errorf("vmBoundaryCounts(%q, profile ignore=%v, deployment ignore=%v) = %v, want %v", tc.kind,
				tc.ceiling.Limits.ConfinementFloors != nil, tc.deploy, got, tc.want)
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
// VM under a profile that sets ignore_vm_boundary or on a deployment that sets WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY;
// unpooled, a container is refused confinement_class_unsupported while a VM on the same runner is recorded CC3.
func TestContainerStillRefusedCC3(t *testing.T) {
	ignoring := capsServer(nil)
	ignoring.cfg.IgnoreVMBoundary = true
	for name, tc := range map[string]struct {
		s *Server
		f *runFold
	}{
		"a container":                    {capsServer(nil), vmFloorFold("", types.ConfinementFloors{})},
		"a VM under ignore_vm_boundary":  {capsServer(nil), vmFloorFold("macos_vm", types.ConfinementFloors{IgnoreVMBoundary: true})},
		"a VM on an ignoring deployment": {ignoring, vmFloorFold("macos_vm", types.ConfinementFloors{})},
	} {
		w := tc.f.w.(*httptest.ResponseRecorder)
		if tc.s.stepConfinement(tc.f, &foldRecorder{}) || !strings.Contains(w.Body.String(), "placement_capability") {
			t.Errorf("%s: %d %s, want a placement_capability refusal", name, w.Code, w.Body.String())
		}
	}

	s := capsServer(&fakeRunner{})
	id := installRunner(t, s, true, laptopCaps(types.CC1))
	floor := types.RunPolicySpec{MinConfinementClass: types.CC3}
	w := httptest.NewRecorder()
	if _, _, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, floor, "", composer.Baseline{}, runPlacement{}); ok ||
		w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "confinement_class_unsupported") {
		t.Errorf("an unpooled container: ok=%v %d %s, want 422 confinement_class_unsupported", ok, w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	if got, _, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, floor, "", composer.Baseline{}, runPlacement{vm: true}); !ok || got != types.CC3 {
		t.Errorf("an unpooled VM: %q ok=%v %s, want CC3", got, ok, w.Body.String())
	}
}

// TestPreflightNamesBoundary: Review's backend row is satisfied for a VM asked CC3 on a pool offering only CC1 and
// missing for a container.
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
}

// TestPreflightHandlerNamesBoundary: POST /runs/preflight answers confinement_boundary for the run it checks, read
// from the handler's own response.
func TestPreflightHandlerNamesBoundary(t *testing.T) {
	srv := pgHarnessConfinement(t, &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}, types.CC1)
	pre := do(t, srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, `{"agent":"codex-cli","repo":"acme/widgets","task":"t"}`)
	if pre.Code != http.StatusOK {
		t.Fatalf("preflight: code = %d, want 200; body=%s", pre.Code, pre.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(pre.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode preflight: %v", err)
	}
	if got["confinement_boundary"] != "container" {
		t.Errorf("confinement_boundary = %v, want container", got["confinement_boundary"])
	}
}

// launchRunner is a deployment runner offering only CC1 that records the class a sign-in route and an exec-output
// question are asked for (runner.SigninTargeter, runner.ExecOutputReporter).
type launchRunner struct {
	*fakeRunner
	signinClass, outputClass types.ConfinementClass
}

func (r *launchRunner) SigninsFor(_ context.Context, class types.ConfinementClass) bool {
	r.signinClass = class
	return true
}

func (r *launchRunner) ExecOutputUncapturedFor(_ context.Context, _ string, class types.ConfinementClass) (bool, bool) {
	r.outputClass = class
	return false, true
}

// executorRunner is a deployment runner offering [CC1] whose configured executor "pool-exec" offers [CC1, CC2]
// (runner.TargetInspector), so a class read from the wrong one shows.
type executorRunner struct{ *fakeRunner }

func (executorRunner) RunnerFacts(string) (runner.TargetFacts, bool) {
	return runner.TargetFacts{}, false
}

func (executorRunner) ExecutorFacts(_ context.Context, name string) (runner.TargetFacts, bool) {
	if name != "pool-exec" {
		return runner.TargetFacts{}, false
	}
	return runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2}}, true
}

// TestRunLaunchClassTargets: a VM recorded CC3 by its own boundary launches at the strongest class of the target its
// row names: a registered runner, a pool's executor (CC2, where the deployment's runner offers only CC1) or the
// deployment's runner. A container run keeps CC3.
func TestRunLaunchClassTargets(t *testing.T) {
	cc1 := &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}
	id := uuid.New()
	byRunner := capsServer(runnerFactsRunner{facts: map[uuid.UUID]runner.TargetFacts{id: {Classes: []types.ConfinementClass{types.CC1}}}})
	vm := types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC3}
	onRunner, onExecutor := vm, vm
	onRunner.RunnerID, onExecutor.RunnerPoolExecutor = &id, "pool-exec"
	for name, tc := range map[string]struct {
		s    *Server
		run  types.AgentRun
		want types.ConfinementClass
	}{
		"a registered runner":   {byRunner, onRunner, types.CC1},
		"a pool's executor":     {capsServer(executorRunner{cc1}), onExecutor, types.CC2},
		"the deployment":        {capsServer(cc1), vm, types.CC1},
		"a container at CC3":    {capsServer(cc1), types.AgentRun{ConfinementClass: types.CC3}, types.CC3},
		"a VM its target meets": {capsServer(&fakeRunner{}), vm, types.CC3},
	} {
		if got := tc.s.runLaunchClass(capsCtx, tc.run); got != tc.want {
			t.Errorf("%s: runLaunchClass = %q, want %q", name, got, tc.want)
		}
	}
}

// TestLaunchClassRoutesSigninAndOutput: a VM recorded CC3 on a [CC1] deployment asks its sign-in route and its
// exec-output capture for CC1, the class its sandbox is created at.
func TestLaunchClassRoutesSigninAndOutput(t *testing.T) {
	rn := &launchRunner{fakeRunner: &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}}
	s := capsServer(rn)
	run := types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC3, SandboxRef: "sb"}
	if !s.signinTarget(capsCtx, run) || rn.signinClass != types.CC1 {
		t.Errorf("sign-in routed for %q, want CC1", rn.signinClass)
	}
	if _, known := s.execOutputCapture(capsCtx, run); !known || rn.outputClass != types.CC1 {
		t.Errorf("exec output asked for %q (known %v), want CC1", rn.outputClass, known)
	}
}

// TestDispatchVMLaunchesAtTargetClass: dispatch creates a VM recorded CC3 on a deployment offering only CC1 with
// SandboxSpec.ConfinementClass CC1, the class the runner accepts; the VM's boundary is what met CC3.
func TestDispatchVMLaunchesAtTargetClass(t *testing.T) {
	rn := &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
	run.MachineKind, run.ConfinementClass = types.MachineLinuxVM, types.CC3
	st.run = run
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "img", Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})
	if rn.createCalls != 1 {
		t.Fatalf("the sandbox was not created; events: %s", auditDump(audit.snapshot(), run.ID))
	}
	if got := rn.lastSpec.ConfinementClass; got != types.CC1 {
		t.Errorf("SandboxSpec.ConfinementClass = %q, want CC1", got)
	}
}

// TestUnflooredVMClassUnchanged: a Linux VM with no floor and no request on a runner offering CC1 is recorded CC1,
// exactly as before its boundary counted.
func TestUnflooredVMClassUnchanged(t *testing.T) {
	s := capsServer(&fakeRunner{})
	id := installRunner(t, s, true, laptopCaps(types.CC1))
	w := httptest.NewRecorder()
	got, _, _, ok := s.resolveEnforcedConfinement(capsCtx, w, types.PlacementLocal, id, types.RunPolicySpec{MinConfinementClass: types.CC1}, "", composer.Baseline{}, runPlacement{vm: true})
	if !ok || got != types.CC1 {
		t.Errorf("an unfloored VM: %q ok=%v %s, want CC1", got, ok, w.Body.String())
	}
}

// vmUnitStore serves one governance profile's chain, or err, beside ownedRunners' rows.
type vmUnitStore struct {
	ownedRunners
	unit types.GovernanceUnit
	err  error
}

func (s vmUnitStore) GetGovernanceUnitChain(context.Context, uuid.UUID) ([]types.GovernanceUnit, error) {
	return []types.GovernanceUnit{s.unit}, s.err
}

// TestRunLaunchClassHonoursIgnoreSwitches: a VM admitted at CC2 on a target that now offers only CC1 keeps CC2, which
// the create refuses, when the deployment or its profile turned its own boundary off, or its profile cannot be read;
// with neither switch set its boundary counts and it launches at CC1.
func TestRunLaunchClassHonoursIgnoreSwitches(t *testing.T) {
	cc1 := &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}
	ignore := types.GovernanceUnit{ID: uuid.New(), Name: "no-vm-boundary",
		Limits: types.GovernanceLimits{ConfinementFloors: &types.ConfinementFloors{IgnoreVMBoundary: true}}}
	plain := types.GovernanceUnit{ID: uuid.New(), Name: "plain"}
	withUnit := func(u types.GovernanceUnit, err error) *Server {
		return &Server{cfg: Config{Runner: cc1, Store: vmUnitStore{ownedRunners: ownedRunners{rows: map[uuid.UUID]types.Runner{}}, unit: u, err: err}}}
	}
	deployment := capsServer(cc1)
	deployment.cfg.IgnoreVMBoundary = true
	run := types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC2, State: types.RunPending}
	profiled := run
	profiled.UnitID = &ignore.ID
	for name, tc := range map[string]struct {
		s    *Server
		run  types.AgentRun
		want types.ConfinementClass
	}{
		"the deployment's switch":           {deployment, run, types.CC2},
		"the profile's switch":              {withUnit(ignore, nil), profiled, types.CC2},
		"a profile that cannot be read":     {withUnit(plain, errors.New("down")), profiled, types.CC2},
		"a profile that sets no switch":     {withUnit(plain, nil), profiled, types.CC1},
		"no profile and no switch":          {capsServer(cc1), run, types.CC1},
		"a target still offering the class": {deployment, types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1}, types.CC1},
	} {
		if got := tc.s.runLaunchClass(capsCtx, tc.run); got != tc.want {
			t.Errorf("%s: runLaunchClass = %q, want %q", name, got, tc.want)
		}
	}
}

// TestDispatchVMKeepsClassWithBoundaryIgnored: with WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY set, dispatch of a VM
// admitted at CC2 on a deployment that now offers only CC1 never asks the runner for CC1: a create it reaches is for CC2.
func TestDispatchVMKeepsClassWithBoundaryIgnored(t *testing.T) {
	rn := &fakeRunner{capsClasses: []types.ConfinementClass{types.CC1}}
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
	srv.cfg.IgnoreVMBoundary = true
	run.MachineKind, run.ConfinementClass = types.MachineLinuxVM, types.CC2
	st.run = run
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "img", Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})
	// The fake runner takes any class: the orchestrator or a remote runner is what refuses an unoffered one.
	if rn.createCalls != 1 {
		t.Fatalf("the sandbox was not created; events: %s", auditDump(audit.snapshot(), run.ID))
	}
	if rn.lastSpec.ConfinementClass != types.CC2 {
		t.Errorf("SandboxSpec.ConfinementClass = %q, want CC2", rn.lastSpec.ConfinementClass)
	}
}
