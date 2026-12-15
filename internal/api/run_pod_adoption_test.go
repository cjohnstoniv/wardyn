// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const adoptedImage = "registry.example.com/team/app@" + imgDigest

func adoptedContainer(name string) client.AdoptedContainer {
	return client.AdoptedContainer{Name: name, Image: adoptedImage, CPUMillis: 500, MemoryMiB: 512}
}

// adoptedRequest is the smallest valid adopted create.
func adoptedRequest() createRunRequest {
	return createRunRequest{
		Experience: client.ExperienceBackground,
		Workload: &client.RunWorkload{Kind: client.WorkloadAdopted, Namespace: "team-a",
			Containers: []client.AdoptedContainer{adoptedContainer("app")}},
	}
}

// TestAdoptedShapeRefusals: each shape rule of an adopted workload, by status and field; a valid one passes.
func TestAdoptedShapeRefusals(t *testing.T) {
	many := func(n int) []client.AdoptedContainer {
		cs := make([]client.AdoptedContainer, n)
		for i := range cs {
			cs[i] = adoptedContainer("c" + strings.Repeat("a", i))
		}
		return cs
	}
	for _, tc := range []struct {
		name   string
		mutate func(w *client.RunWorkload)
		want   string // "" passes; else a substring of the refusal sentence
	}{
		{"valid", func(*client.RunWorkload) {}, ""},
		{"sixteen containers", func(w *client.RunWorkload) { w.Containers = many(16) }, ""},
		{"namespace missing", func(w *client.RunWorkload) { w.Namespace = "" }, "workload.namespace"},
		{"namespace not a DNS label", func(w *client.RunWorkload) { w.Namespace = "Team_A" }, "workload.namespace"},
		{"namespace too long", func(w *client.RunWorkload) { w.Namespace = strings.Repeat("a", 64) }, "workload.namespace"},
		{"no containers", func(w *client.RunWorkload) { w.Containers = nil }, "workload.containers"},
		{"seventeen containers", func(w *client.RunWorkload) { w.Containers = many(17) }, "workload.containers"},
		{"duplicate names", func(w *client.RunWorkload) {
			w.Containers = []client.AdoptedContainer{adoptedContainer("app"), adoptedContainer("app")}
		}, "names two containers"},
		{"name not a DNS label", func(w *client.RunWorkload) { w.Containers[0].Name = "App" }, "workload.containers[0].name"},
		{"unpinned image", func(w *client.RunWorkload) { w.Containers[0].Image = "registry.example.com/team/app:1" }, "workload.containers[0].image"},
		{"no cpu", func(w *client.RunWorkload) { w.Containers[0].CPUMillis = 0 }, "cpu_millis"},
		{"no memory", func(w *client.RunWorkload) { w.Containers[0].MemoryMiB = 0 }, "memory_mib"},
		{"an agent", func(w *client.RunWorkload) { w.Agent = "claude-code" }, "starts nothing"},
		{"a task", func(w *client.RunWorkload) { w.Task = "fix it" }, "starts nothing"},
		{"a command", func(w *client.RunWorkload) { w.Command = "make" }, "starts nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := adoptedRequest()
			tc.mutate(req.Workload)
			ref := runModeShapeRefusal(req)
			if tc.want == "" {
				if ref != nil {
					t.Fatalf("refused: %+v", ref)
				}
				return
			}
			if ref == nil || ref.status != http.StatusBadRequest || ref.body.Reason != reasonRunModeInvalid || !strings.Contains(ref.body.Error, tc.want) {
				t.Fatalf("refusal = %+v, want 400 %s naming %q", ref, reasonRunModeInvalid, tc.want)
			}
		})
	}
}

// TestAdoptedRequestRefusesSandboxFields: one case per field an adopted run cannot carry, each 422
// request_field_unavailable naming the field.
func TestAdoptedRequestRefusesSandboxFields(t *testing.T) {
	id := uuid.New()
	n := 5
	for _, tc := range []struct {
		field  string
		mutate func(r *createRunRequest)
	}{
		{"interactive", func(r *createRunRequest) { r.Interactive = true }},
		{"interactive_start", func(r *createRunRequest) { r.InteractiveStart = "agent" }},
		{"startup", func(r *createRunRequest) { r.Startup = &client.RunStartup{Kind: client.StartupNone} }},
		{"tools", func(r *createRunRequest) {
			r.Tools = []client.IncludedTool{{ID: "claude-code", Kind: client.IncludedToolHarness}}
		}},
		{"model_provider", func(r *createRunRequest) { r.ModelProvider = "bedrock-team" }},
		{"model", func(r *createRunRequest) { r.Model = "m" }},
		{"repo", func(r *createRunRequest) { r.Repo = "acme/widgets" }},
		{"workspace_id", func(r *createRunRequest) { r.WorkspaceID = &id }},
		{"workspaces", func(r *createRunRequest) { r.Workspaces = []client.WorkspaceSelection{{WorkspaceID: id.String()}} }},
		{"drive", func(r *createRunRequest) { r.Drive = &client.DriveSelection{Enabled: true} }},
		{"drives", func(r *createRunRequest) { r.Drives = []client.DriveAttachment{{}} }},
		{"keep_work_folder", func(r *createRunRequest) { r.KeepWorkFolder = true }},
		{"machine", func(r *createRunRequest) { r.Machine = &client.RunMachine{Keep: true} }},
		{"local_folder", func(r *createRunRequest) { r.LocalFolder = &types.RunLocalFolder{} }},
		{"start_folder", func(r *createRunRequest) { r.StartFolder = &client.StartFolder{Kind: client.StartFolderImageDefault} }},
		{"inline_policy.workspace_mounts", func(r *createRunRequest) {
			r.InlinePolicy = &client.RunPolicySpec{WorkspaceMounts: []types.WorkspaceMount{{Target: "/work"}}}
		}},
		{"inline_policy.workspace_repos", func(r *createRunRequest) {
			r.InlinePolicy = &client.RunPolicySpec{WorkspaceRepos: []types.WorkspaceRepo{{}}}
		}},
		{"inline_policy.eligible_grants", func(r *createRunRequest) {
			r.InlinePolicy = &client.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}
		}},
		{"policy_id", func(r *createRunRequest) { r.PolicyID = &id }},
		{"policy_overlay", func(r *createRunRequest) { r.PolicyOverlay = json.RawMessage(`{"allowed_domains":["example.com"]}`) }},
		{"integration_id", func(r *createRunRequest) { r.IntegrationID = "int-1" }},
		{"overrides.agent.add_secrets", func(r *createRunRequest) {
			r.Overrides = &client.RunOverrides{Agent: &client.AgentOverrides{AddSecrets: []client.SecretOverride{{}}}}
		}},
		{"containers", func(r *createRunRequest) { r.Containers = []client.RunContainer{{Name: "k"}} }},
		{"image", func(r *createRunRequest) { r.Image = adoptedImage }},
		{"allowed_image", func(r *createRunRequest) { r.AllowedImage = adoptedImage }},
		{"devcontainer_repo", func(r *createRunRequest) { r.DevcontainerRepo = "acme/dev" }},
		{"devcontainer_ref", func(r *createRunRequest) { r.DevcontainerRef = "main" }},
		{"machine_kind", func(r *createRunRequest) { r.MachineKind = "linux_vm" }},
		{"macos_base", func(r *createRunRequest) { r.MacOSBase = "base" }},
		{"windows_image", func(r *createRunRequest) { r.WindowsImage = "img" }},
		{"desktop_window", func(r *createRunRequest) { r.DesktopWindow = "open" }},
		{"gpu", func(r *createRunRequest) { r.GPU = "any" }},
		{"shape", func(r *createRunRequest) { r.Shape = client.RunShapeAgentTask }},
		{"components", func(r *createRunRequest) { r.Components = []client.ComponentRef{{ID: &id}} }},
		{"inputs", func(r *createRunRequest) { r.Inputs = []uuid.UUID{id} }},
		{"service", func(r *createRunRequest) { r.Service = &types.RunService{} }},
		{"start_at", func(r *createRunRequest) {
			r.StartAt = time.Now().Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
		}},
		{"start_time_zone", func(r *createRunRequest) { r.StartTimeZone = "UTC" }},
		{"max_wait_sec", func(r *createRunRequest) { r.MaxWaitSec = &n }},
		{"placement", func(r *createRunRequest) { r.Placement = types.PlacementLocal }},
		{"runner_id", func(r *createRunRequest) { r.RunnerID = id.String() }},
		{"runner_pool_id", func(r *createRunRequest) { r.RunnerPoolID = id.String() }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			req := adoptedRequest()
			tc.mutate(&req)
			ref := adoptedRequestRefusal(req)
			if ref == nil || ref.status != http.StatusUnprocessableEntity || ref.body.Reason != reasonRequestFieldUnavailable || ref.body.Field != tc.field {
				t.Fatalf("refusal = %+v, want 422 %s naming %s", ref, reasonRequestFieldUnavailable, tc.field)
			}
			if again := runModeShapeRefusal(req); again == nil || again.body.Reason != reasonRequestFieldUnavailable && again.body.Reason != reasonRunModeInvalid {
				t.Errorf("the shape layer let %s through: %+v", tc.field, again)
			}
		})
	}
	if ref := adoptedRequestRefusal(adoptedRequest()); ref != nil {
		t.Errorf("a plain adopted request was refused: %+v", ref)
	}
	other := createRunRequest{Repo: "acme/widgets", Image: adoptedImage}
	if ref := adoptedRequestRefusal(other); ref != nil {
		t.Errorf("a request that is not adopted was held to the adopted rule: %+v", ref)
	}
}

// An adopted run is never interactive and has no agent, so nothing coerces it to an idle sandbox or reads a
// harness for it.
func TestAdoptedRunIsNotInteractiveAndNamesNoAgent(t *testing.T) {
	req := adoptedRequest()
	if requestIsInteractive(req) {
		t.Error("an adopted run reads as interactive")
	}
	if got := taskAgents(req); len(got) != 0 {
		t.Errorf("taskAgents = %v, want none", got)
	}
	if ref := applyRunMode(&req); ref != nil {
		t.Fatalf("applyRunMode refused a valid adopted request: %+v", ref)
	}
	if req.Agent != "" || req.Task != "" || req.TaskMode != "" || req.Interactive {
		t.Errorf("projection set agent %q task %q task_mode %q interactive %v, want nothing", req.Agent, req.Task, req.TaskMode, req.Interactive)
	}
	if !requestIsInteractive(createRunRequest{}) {
		t.Error("a task-less request that is not adopted stopped reading as interactive")
	}
}

// TestAdoptedImageGrantAndExecDeny: an ungranted image is refused at workload.containers[0]; more than sixteen containers
// are refused by their count before any image is read; DenyTaskModeExec refuses an adopted run; an operator
// is held to none of it.
func TestAdoptedImageGrantAndExecDeny(t *testing.T) {
	req := adoptedRequest()
	member := memberCtx(nil)
	none := &Server{cfg: Config{Store: &capStore{enf: map[string]bool{capImage: true}}}}
	_, refusal := none.runRequestGovernance(governReq(member), req)
	if refusal == nil || refusal.decision == nil || refusal.decision.Target != "runs.image" || refusal.decision.Reason != authz.ReasonBYOIUser ||
		!strings.Contains(refusal.decision.Sentence, "workload.containers[0]") {
		t.Fatalf("an ungranted image: refusal = %+v, want runs.image denied naming workload.containers[0]", refusal)
	}

	granting := &Server{cfg: Config{Store: &capStore{enf: map[string]bool{capImage: true},
		grants: []types.CapabilityGrant{grant(types.CapabilitySubjectAll, "", capImage, imgPrefix, types.CapabilityAllow)}}}}
	if _, refusal := granting.runRequestGovernance(governReq(member), req); refusal != nil && refusal.decision != nil && refusal.decision.Target == "runs.image" {
		t.Errorf("a granted image was refused: %+v", refusal)
	}

	// Seventeen containers whose images are all malformed: a loop over them would answer the first image's shape.
	over := adoptedRequest()
	over.Workload.Containers = make([]client.AdoptedContainer, maxAdoptedContainers+1)
	for i := range over.Workload.Containers {
		over.Workload.Containers[i] = client.AdoptedContainer{Name: "c", Image: "not-pinned"}
	}
	_, refusal = none.runRequestGovernance(governReq(member), over)
	if refusal == nil || refusal.body.Reason != reasonRunModeInvalid || !strings.Contains(refusal.body.Error, "workload.containers: 17 containers exceeds") {
		t.Errorf("seventeen containers: refusal = %+v, want the count refusal before any image check", refusal)
	}

	admin := operatorCtx(capSub, capEmail, oidc.RoleAdmin)
	if _, refusal := none.runRequestGovernance(governReq(admin), req); refusal != nil {
		t.Errorf("an operator was held to the image grant: %+v", refusal)
	}

	s := &Server{cfg: Config{Store: &capStore{}}}
	unit := &ResolvedUnit{Name: "walled", Composed: true, Chain: []unitLink{{Name: "walled"}, {Name: "base", Locked: []string{"deny_task_mode_exec"}}}}
	closed := governanceCeiling{Unit: unit, Limits: types.GovernanceLimits{DenyTaskModeExec: true}}
	r := governReq(member)
	refusal = s.runGovernancePosture(r, req, closed, true)
	if refusal == nil || refusal.decision == nil || refusal.decision.Status != http.StatusForbidden || refusal.decision.Reason != authz.ReasonGovernanceUnit ||
		!strings.Contains(refusal.decision.Sentence, `adopted pods are not allowed by your governance profile "walled"`) {
		t.Fatalf("DenyTaskModeExec: refusal = %+v, want a governance_unit denial naming the profile", refusal)
	}
	if refusal := s.runGovernancePosture(r, req, governanceCeiling{Unit: unit}, true); refusal != nil {
		t.Errorf("a profile that allows exec refused an adopted run: %+v", refusal)
	}
	deny := governanceCeiling{Unit: unit, Limits: types.GovernanceLimits{DenyInteractive: true}}
	if refusal := s.runGovernancePosture(r, req, deny, true); refusal != nil {
		t.Errorf("DenyInteractive refused an adopted run, which is never interactive: %+v", refusal)
	}
}

// stepAdopted runs stepPodAdoption over a fold for req at mode, the seam answering ready.
func stepAdopted(t *testing.T, s *Server, req createRunRequest, mode foldMode, place runPlacement, ready bool) (*runFold, *httptest.ResponseRecorder, bool) {
	t.Helper()
	s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) {
		if ready {
			return true, ""
		}
		return false, "this server does not run adopted pods yet"
	}
	w := httptest.NewRecorder()
	f := &runFold{mode: mode, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
		ceiling: governanceCeiling{Unit: &ResolvedUnit{Name: "Platform"}}, place: place,
		spec: types.RunPolicySpec{Resources: &types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096}}}
	return f, w, s.stepPodAdoption(f, nil)
}

// TestAdoptedStepPodAdoption: the fold's checks in order (placement, readiness, recording, start after readback,
// budget), and a ticket read at create only whose stored hash is over the ticket string.
func TestAdoptedStepPodAdoption(t *testing.T) {
	newServer := func(org types.RunnerPoolDefaults, readback bool) *Server {
		s := capsServer(&fakeRunner{})
		s.cfg.Store = &macRecordingStore{ownedRunners: s.cfg.Store.(ownedRunners), org: org}
		s.cfg.StartAfterReadback = readback
		return s
	}
	refused := func(t *testing.T, w *httptest.ResponseRecorder, ok bool, want string) {
		t.Helper()
		var b errorBody
		if ok || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil ||
			b.Reason != reasonRequestFieldUnavailable || b.Field != "workload.namespace" || !strings.Contains(b.Error, want) {
			t.Fatalf("ok=%v %d %s, want 422 %s naming workload.namespace and %q", ok, w.Code, w.Body.String(), reasonRequestFieldUnavailable, want)
		}
	}
	t.Run("not served yet", func(t *testing.T) {
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), adoptedRequest(), foldCreate, runPlacement{}, false)
		refused(t, w, ok, "this server does not run adopted pods yet")
	})
	t.Run("the real seam answers not served", func(t *testing.T) {
		s := newServer(types.RunnerPoolDefaults{}, true)
		w := httptest.NewRecorder()
		req := adoptedRequest()
		f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req}
		refused(t, w, s.stepPodAdoption(f, nil), "no governed namespace for adopted pods")
	})
	t.Run("a pool that places it on a runner", func(t *testing.T) {
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), adoptedRequest(), foldCreate, runPlacement{pooled: true, placement: types.PlacementLocal}, true)
		refused(t, w, ok, "runner pool")
	})
	t.Run("a pool that places it on this server's own executors", func(t *testing.T) {
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), adoptedRequest(), foldCreate, runPlacement{pooled: true, placement: types.PlacementRemote}, true)
		if !ok {
			t.Fatalf("refused: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("a run that would wait in its pool's queue", func(t *testing.T) {
		s := newServer(types.RunnerPoolDefaults{}, true)
		s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
		w := httptest.NewRecorder()
		req := adoptedRequest()
		f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
			place: runPlacement{pooled: true, placement: types.PlacementRemote}, queued: true}
		refused(t, w, s.stepPodAdoption(f, nil), "cannot wait in its runner pool's queue")
	})
	t.Run("recording required", func(t *testing.T) {
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{Recording: types.RecordingRequired}, true), adoptedRequest(), foldCreate, runPlacement{}, true)
		refused(t, w, ok, "your organisation requires session recording, which Wardyn cannot do inside a pod it did not create")
	})
	t.Run("start after readback off", func(t *testing.T) {
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, false), adoptedRequest(), foldCreate, runPlacement{}, true)
		refused(t, w, ok, "adopted pods need WARDYN_START_AFTER_READBACK on, so the run's proxy is proven before the pod starts")
	})
	t.Run("over budget", func(t *testing.T) {
		req := adoptedRequest()
		req.Workload.Containers = []client.AdoptedContainer{adoptedContainer("a"), {Name: "b", Image: adoptedImage, CPUMillis: 1600, MemoryMiB: 512}}
		_, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), req, foldCreate, runPlacement{}, true)
		var b errorBody
		if ok || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Reason != reasonRunContainersOverBudget || b.Field != "workload.containers" {
			t.Fatalf("ok=%v %d %s, want 422 %s on workload.containers", ok, w.Code, w.Body.String(), reasonRunContainersOverBudget)
		}
	})
	t.Run("create reads a ticket and keeps its hash", func(t *testing.T) {
		f, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), adoptedRequest(), foldCreate, runPlacement{}, true)
		if !ok {
			t.Fatalf("refused: %d %s", w.Code, w.Body.String())
		}
		if len(f.adoptionTicket) != 43 {
			t.Fatalf("ticket %q has %d characters, want 43", f.adoptionTicket, len(f.adoptionTicket))
		}
		sum := sha256.Sum256([]byte(f.adoptionTicket))
		if string(f.adopted.TicketSHA256) != string(sum[:]) {
			t.Errorf("stored hash %x, want sha256 of the ticket string %x", f.adopted.TicketSHA256, sum)
		}
		if f.adopted.Namespace != "team-a" || len(f.adopted.Containers) != 1 || f.adopted.Containers[0].Image != adoptedImage {
			t.Errorf("terms = %+v", f.adopted)
		}
	})
	t.Run("the dry doors read no ticket", func(t *testing.T) {
		for _, mode := range []foldMode{foldPreflight, foldPreview} {
			f, w, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, true), adoptedRequest(), mode, runPlacement{}, true)
			if !ok || f.adoptionTicket != "" || len(f.adopted.TicketSHA256) != 0 {
				t.Errorf("mode %d: ok=%v ticket %q hash %x (%d %s), want none", mode, ok, f.adoptionTicket, f.adopted.TicketSHA256, w.Code, w.Body.String())
			}
		}
	})
	t.Run("a run that is not adopted passes untouched", func(t *testing.T) {
		f, _, ok := stepAdopted(t, newServer(types.RunnerPoolDefaults{}, false), createRunRequest{Agent: "claude-code"}, foldCreate, runPlacement{}, false)
		if !ok || f.adopted != nil || f.adoptionTicket != "" {
			t.Errorf("ok=%v adopted=%+v", ok, f.adopted)
		}
	})
}

// TestAdoptedGrantsRefusal: a resolved policy that carries a credential grant refuses an adopted run, naming policy
// (whatever put the grants there) and one neutral sentence; it names inline_policy only when the request's own inline
// policy holds them; a policy with none passes. The step answers it before any other check, and a run that is not
// adopted is not asked.
func TestAdoptedGrantsRefusal(t *testing.T) {
	grants := types.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}
	for _, tc := range []struct {
		name  string
		req   createRunRequest
		spec  types.RunPolicySpec
		field string // "" passes
	}{
		{"no grants", adoptedRequest(), types.RunPolicySpec{}, ""},
		{"the default policy carries grants", adoptedRequest(), grants, "policy"},
		{"an inline policy whose grants came from elsewhere", func() createRunRequest {
			r := adoptedRequest()
			r.InlinePolicy = &client.RunPolicySpec{}
			return r
		}(), grants, "policy"},
		{"an inline policy that holds grants", func() createRunRequest {
			r := adoptedRequest()
			r.InlinePolicy = &client.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}
			return r
		}(), grants, "inline_policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := adoptedGrantsRefusal(tc.req, tc.spec)
			if tc.field == "" {
				if ref != nil {
					t.Fatalf("refused: %+v", ref)
				}
				return
			}
			if ref == nil || ref.status != http.StatusUnprocessableEntity || ref.body.Reason != reasonRequestFieldUnavailable || ref.body.Field != tc.field {
				t.Fatalf("refusal = %+v, want 422 %s naming %s", ref, reasonRequestFieldUnavailable, tc.field)
			}
			if !strings.Contains(ref.body.Error, "the policy this run resolves to carries 1 credential grant(s)") {
				t.Errorf("sentence = %q, want the neutral one", ref.body.Error)
			}
		})
	}
	s := capsServer(&fakeRunner{})
	s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
	w := httptest.NewRecorder()
	req := adoptedRequest()
	f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req, spec: grants}
	if s.stepPodAdoption(f, nil) || w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"field":"policy"`) {
		t.Errorf("stepPodAdoption with a granting default policy: %d %s, want 422 naming policy", w.Code, w.Body.String())
	}
}

// TestAdoptedRecordingRefusalMsg: each layer that makes recording a minimum has its own sentence, and the required one is
// the sentence create has always given.
func TestAdoptedRecordingRefusalMsg(t *testing.T) {
	seen := map[string]bool{}
	for _, src := range []types.RecordingFloorSource{types.RecordingFloorRequired, types.RecordingFloorOrgLocked, types.RecordingFloorCeiling, types.RecordingFloorWalls} {
		msg := adoptedRecordingRefusalMsg(src)
		if seen[msg] || !strings.HasSuffix(msg, "which Wardyn cannot do inside a pod it did not create") {
			t.Errorf("%s: sentence %q repeats another or loses its ending", src, msg)
		}
		seen[msg] = true
	}
	if got, want := adoptedRecordingRefusalMsg(types.RecordingFloorRequired), "your organisation requires session recording, which Wardyn cannot do inside a pod it did not create"; got != want {
		t.Errorf("required sentence = %q, want %q", got, want)
	}
	if !strings.Contains(adoptedRecordingRefusalMsg(types.RecordingFloorWalls), "walls") {
		t.Error("the walls sentence does not name walls")
	}
}

// TestAdoptedRecordingLevelRefusedAtCreate: an adopted run whose policy chooses a recording level above off, whose
// organisation's default is above off, or whose wall preset sets a recording floor, is refused at create (422, the
// sentence names the source); a policy that chooses off, or none, passes. The same levels are refused at dispatch
// (TestAdoptedRecordingOffResolvesTheChoice).
func TestAdoptedRecordingLevelRefusedAtCreate(t *testing.T) {
	terminal := types.RecordingTerminal
	for _, tc := range []struct {
		name   string
		level  types.RecordingLevel
		site   types.SiteConfig
		preset *types.WallPresetOnRun
		field  string // "" passes
		want   string
	}{
		{"no level chosen", "", types.SiteConfig{}, nil, "", ""},
		{"the policy chooses off", types.RecordingOff, types.SiteConfig{}, nil, "", ""},
		{"the policy chooses terminal", terminal, types.SiteConfig{}, nil, "recording", "this run's policy sets a session recording level"},
		{"the organisation's unlocked default is terminal", "", types.SiteConfig{Recording: &types.SiteRecording{Level: terminal}}, nil,
			"recording", "your organisation's default session recording level"},
		{"a wall preset sets a floor", "", types.SiteConfig{}, &types.WallPresetOnRun{Spec: types.PersonalWallsSpec{Recording: &terminal}},
			"workload.namespace", "your walls set a minimum session recording level"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := capsServer(&fakeRunner{})
			s.cfg.Store = &macRecordingStore{ownedRunners: s.cfg.Store.(ownedRunners), site: tc.site}
			s.cfg.StartAfterReadback = true
			s.cfg.RecordingStore = fsRecordingStore(t)
			s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
			w := httptest.NewRecorder()
			req := adoptedRequest()
			f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
				ceiling: governanceCeiling{Unit: &ResolvedUnit{Name: "Platform"}}, source: policySourceRecord{wallPreset: tc.preset},
				spec: types.RunPolicySpec{Recording: tc.level, Resources: &types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096}}}
			ok := s.stepPodAdoption(f, nil)
			if tc.field == "" {
				if !ok {
					t.Fatalf("refused: %d %s", w.Code, w.Body.String())
				}
				return
			}
			var b errorBody
			if ok || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil ||
				b.Reason != reasonRequestFieldUnavailable || b.Field != tc.field || !strings.Contains(b.Error, tc.want) {
				t.Fatalf("ok=%v %d %s, want 422 %s naming %s and %q", ok, w.Code, w.Body.String(), reasonRequestFieldUnavailable, tc.field, tc.want)
			}
		})
	}
}

// TestAdoptedRecordingOutputRefusedAtCreate: an adopted run whose output its policy, or the ceiling that binds it, keeps in
// its recording only is refused at create (422, field recording_output), with no recording level chosen and whether or not
// the server keeps recordings; an operator's ceiling binds no one and streaming passes. Dispatch refuses the same
// (TestAdoptedRecordingOffRefusesRecordingOnlyOutput).
func TestAdoptedRecordingOutputRefusedAtCreate(t *testing.T) {
	only := types.RecordingOutputOnly
	member := func(o types.RecordingOutput) governanceCeiling {
		return governanceCeiling{Unit: &ResolvedUnit{Name: "Platform"}, Spec: types.RunPolicySpec{RecordingOutput: o}}
	}
	for _, tc := range []struct {
		name    string
		output  types.RecordingOutput
		ceiling governanceCeiling
		store   bool
		want    string // "" passes
	}{
		{"the policy asks", only, member(""), true, "this run's policy keeps its output in its recording only"},
		{"the policy asks, no recording store", only, member(""), false, "this run's policy keeps its output in its recording only"},
		{"the ceiling asks", types.RecordingOutputStream, member(only), true, "your governance profile keeps a run's output in its recording only"},
		{"an operator's ceiling binds no one", "", governanceCeiling{Operator: true, Spec: types.RunPolicySpec{RecordingOutput: only}}, true, ""},
		{"the output streams", types.RecordingOutputStream, member(types.RecordingOutputStream), true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := capsServer(&fakeRunner{})
			s.cfg.Store = &macRecordingStore{ownedRunners: s.cfg.Store.(ownedRunners)}
			s.cfg.StartAfterReadback = true
			if tc.store {
				s.cfg.RecordingStore = fsRecordingStore(t)
			}
			s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
			w := httptest.NewRecorder()
			req := adoptedRequest()
			f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
				ceiling: tc.ceiling, spec: types.RunPolicySpec{RecordingOutput: tc.output, Resources: &types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096}}}
			ok := s.stepPodAdoption(f, nil)
			if tc.want == "" {
				if !ok {
					t.Fatalf("refused: %d %s", w.Code, w.Body.String())
				}
				return
			}
			var b errorBody
			if ok || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil ||
				b.Reason != reasonRequestFieldUnavailable || b.Field != "recording_output" || !strings.Contains(b.Error, tc.want) {
				t.Fatalf("ok=%v %d %s, want 422 %s naming recording_output and %q", ok, w.Code, w.Body.String(), reasonRequestFieldUnavailable, tc.want)
			}
		})
	}
}

// adoptedCreateFold runs stepPodAdoption at create for an adopted run whose policy allows domains, on a server whose
// site config is site and whose secret store holds secrets, and returns whether it passed and the response.
func adoptedCreateFold(t *testing.T, site types.SiteConfig, secrets []string, domains ...string) (bool, *httptest.ResponseRecorder) {
	t.Helper()
	s := capsServer(&fakeRunner{})
	s.cfg.Store = &macRecordingStore{ownedRunners: s.cfg.Store.(ownedRunners), site: site}
	s.cfg.StartAfterReadback = true
	m := map[string][]byte{}
	for _, n := range secrets {
		m[n] = []byte("token")
	}
	s.cfg.Secrets = &memSecrets{m: m}
	s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
	w := httptest.NewRecorder()
	req := adoptedRequest()
	f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
		ceiling: governanceCeiling{Unit: &ResolvedUnit{Name: "Platform"}},
		spec:    types.RunPolicySpec{AllowedDomains: domains, Resources: &types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096}}}
	return s.stepPodAdoption(f, nil), w
}

// TestAdoptedRedirectCredentialRefusedAtCreate: an adopted run whose policy reaches a public host that a redirect of the
// organisation fronts with a token is refused at create (422, field policy, naming the host and the credential), since
// dispatch would add that token to the proxy of a pod that cannot take it. A redirect with no token, a token whose secret
// is missing, or a redirect that fronts no allowed host does not refuse it.
func TestAdoptedRedirectCredentialRefusedAtCreate(t *testing.T) {
	redirect := func(token string) types.SiteConfig {
		return types.SiteConfig{EgressRedirects: []types.EgressRedirect{
			{From: "https://registry.npmjs.org", To: "https://art.corp/api/npm/", TokenSecretRef: token, Ecosystem: "npm"}}}
	}
	for _, tc := range []struct {
		name    string
		site    types.SiteConfig
		secrets []string
		domains []string
		want    string // "" passes
	}{
		{"a tokened redirect fronts an allowed host", redirect("art-token"), []string{"art-token"}, []string{"registry.npmjs.org"}, "registry.npmjs.org"},
		{"a tokened redirect fronts a host a wildcard entry allows", redirect("art-token"), []string{"art-token"}, []string{"*.npmjs.org"}, "registry.npmjs.org"},
		{"the redirect has no token", redirect(""), nil, []string{"registry.npmjs.org"}, ""},
		{"the token's secret is not stored", redirect("art-token"), nil, []string{"registry.npmjs.org"}, ""},
		{"the redirect fronts no allowed host", redirect("art-token"), []string{"art-token"}, []string{"github.com"}, ""},
		{"no redirect", types.SiteConfig{}, nil, []string{"registry.npmjs.org"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, w := adoptedCreateFold(t, tc.site, tc.secrets, tc.domains...)
			if tc.want == "" {
				if !ok {
					t.Fatalf("refused: %d %s", w.Code, w.Body.String())
				}
				return
			}
			var b errorBody
			if ok || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil ||
				b.Reason != reasonRequestFieldUnavailable || b.Field != "policy" || !strings.Contains(b.Error, tc.want) ||
				!strings.Contains(b.Error, "cannot be given that credential") {
				t.Fatalf("ok=%v %d %s, want 422 %s naming policy, %q and the credential", ok, w.Code, w.Body.String(), reasonRequestFieldUnavailable, tc.want)
			}
		})
	}
}

// TestAdoptedRecordingLevelNotRefusedAtCreateWithoutAStore: a server that keeps no recordings records no run, so a level
// does not refuse an adopted run at create; the same policy with a store is refused.
func TestAdoptedRecordingLevelNotRefusedAtCreateWithoutAStore(t *testing.T) {
	for _, store := range []bool{false, true} {
		s := capsServer(&fakeRunner{})
		s.cfg.Store = &macRecordingStore{ownedRunners: s.cfg.Store.(ownedRunners)}
		s.cfg.StartAfterReadback = true
		if store {
			s.cfg.RecordingStore = fsRecordingStore(t)
		}
		s.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
		w := httptest.NewRecorder()
		req := adoptedRequest()
		f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req,
			ceiling: governanceCeiling{Unit: &ResolvedUnit{Name: "Platform"}},
			spec:    types.RunPolicySpec{Recording: types.RecordingTerminal, Resources: &types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096}}}
		if ok := s.stepPodAdoption(f, nil); ok == store {
			t.Errorf("store %v: stepPodAdoption = %v (%d %s), want refused only with a store", store, ok, w.Code, w.Body.String())
		}
	}
}

// TestAdoptedClassNotServedRefusedAtCreate: a run whose enforced class the governed substrate does not serve (another
// substrate, Docker for CC2, takes it, so the orchestrator left it out of the RuntimeClass names) is refused at create,
// naming the class; CC1, whose name is "", is served when it is listed; a served class passes.
func TestAdoptedClassNotServedRefusedAtCreate(t *testing.T) {
	sup := adoptSupport(true, "")
	sup.RuntimeClassNames = map[types.ConfinementClass]string{types.CC1: ""}
	srv := capsServer(&adoptCapsRunner{fakeRunner: &fakeRunner{}, support: sup})
	ctx := context.Background()
	if ok, why := srv.podAdoptionReady(ctx, runPlacement{}, adoptNamespace, types.CC2); ok || !strings.Contains(why, "confinement class CC2") {
		t.Errorf("CC2 with only CC1 served: ready = %v (%q), want a refusal naming CC2", ok, why)
	}
	if ok, why := srv.podAdoptionReady(ctx, runPlacement{}, adoptNamespace, types.CC1); !ok {
		t.Errorf("CC1 listed with the empty name: refused (%q), want ready", why)
	}
	if ok, why := srv.podAdoptionReady(ctx, runPlacement{}, adoptNamespace, ""); !ok {
		t.Errorf("an empty class with CC1 listed: refused (%q), want it read as CC1 and ready", why)
	}
	onlyCC2 := adoptSupport(true, "")
	onlyCC2.RuntimeClassNames = map[types.ConfinementClass]string{types.CC2: "gvisor"}
	other := capsServer(&adoptCapsRunner{fakeRunner: &fakeRunner{}, support: onlyCC2})
	if ok, why := other.podAdoptionReady(ctx, runPlacement{}, adoptNamespace, ""); ok || !strings.Contains(why, "confinement class CC1") {
		t.Errorf("an empty class when only CC2 is served: ready = %v (%q), want a refusal naming CC1", ok, why)
	}
	sup.RuntimeClassNames[types.CC2] = "gvisor"
	if ok, why := srv.podAdoptionReady(ctx, runPlacement{}, adoptNamespace, types.CC2); !ok {
		t.Errorf("CC2 served: refused (%q), want ready", why)
	}
	// The create step: the same refusal, on workload.namespace.
	delete(sup.RuntimeClassNames, types.CC2)
	srv.cfg.StartAfterReadback = true
	w := httptest.NewRecorder()
	req := adoptedRequest()
	f := &runFold{mode: foldCreate, w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req, enforced: types.CC2}
	var b errorBody
	if srv.stepPodAdoption(f, nil) || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil ||
		b.Reason != reasonRequestFieldUnavailable || b.Field != "workload.namespace" || !strings.Contains(b.Error, "confinement class CC2") {
		t.Errorf("a CC2 run when only CC1 is served: %d %s, want 422 naming workload.namespace and CC2", w.Code, w.Body.String())
	}
}

// TestAdoptedIdempotencyNeverStoresTicket: no answer holding a ticket is ever kept for a replay, and the
// body's kind is read for the Idempotency-Key refusal.
func TestAdoptedIdempotencyNeverStoresTicket(t *testing.T) {
	withTicket, err := json.Marshal(createRunResponse{AgentRun: types.AgentRun{ID: uuid.New()}, AdoptionTicket: strings.Repeat("a", 43),
		Adoption: &client.RunAdoption{Namespace: "team-a", State: "waiting"}})
	if err != nil || !carriesAdoptionTicket(withTicket) {
		t.Fatalf("an answer with a ticket (%v) is not seen as carrying one: %s", err, withTicket)
	}
	without, err := json.Marshal(createRunResponse{AgentRun: types.AgentRun{ID: uuid.New()}, Adoption: &client.RunAdoption{Namespace: "team-a", State: "waiting"}})
	if err != nil || carriesAdoptionTicket(without) {
		t.Fatalf("a rebuilt answer (%v) carries a ticket: %s", err, without)
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"workload":{"kind":"adopted","namespace":"n"}}`, true},
		{`{"workload":{"kind":"command","command":"make"}}`, false},
		{`{"agent":"claude-code"}`, false},
		{`not json`, false},
	} {
		if got := adoptedBody([]byte(tc.body)); got != tc.want {
			t.Errorf("adoptedBody(%s) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

// TestAdoptionView: the three states, the fixed requirements, and nothing that names the ticket.
func TestAdoptionView(t *testing.T) {
	id := uuid.New()
	s := &Server{}
	base := types.RunPodAdoption{Namespace: "team-a", TicketSHA256: []byte("secret-hash"),
		Containers: []types.RunAdoptedContainer{{Name: "app", Image: adoptedImage, CPUMillis: 500, MemoryMiB: 512}}}
	bound, refused := base, base
	bound.PodName, bound.PodUID = "app-0", "uid-1"
	refused.Refusal = "the pod carried an image the run did not admit"
	for _, tc := range []struct {
		name  string
		a     types.RunPodAdoption
		state string
	}{{"waiting", base, "waiting"}, {"bound", bound, "bound"}, {"refused", refused, "refused"}} {
		v := s.adoptionView(context.Background(), id, types.CC2, tc.a)
		if v.State != tc.state || v.Namespace != "team-a" {
			t.Errorf("%s: view %+v", tc.name, v)
		}
		req := v.PodRequirements
		if req.SchedulingGate != "wardyn.dev/adopt" || req.TicketAnnotation != "wardyn.dev/run-ticket" ||
			req.EnvConfigMap != "wardyn-run-"+id.String()+"-env" || req.CAConfigMap != "wardyn-run-"+id.String()+"-ca" ||
			req.Labels["wardyn.managed"] != "true" || req.Labels["wardyn.component"] != "adopted" || req.Labels["wardyn.run-id"] != id.String() ||
			len(req.Containers) != 1 || req.Containers[0].Image != adoptedImage {
			t.Errorf("%s: requirements %+v", tc.name, req)
		}
		raw, _ := json.Marshal(v)
		if strings.Contains(string(raw), "secret-hash") || strings.Contains(strings.ToLower(string(raw)), "ticket_sha") {
			t.Errorf("%s: view names the hash: %s", tc.name, raw)
		}
	}
	data := map[string]any{}
	stampPodAdoption(data, &bound)
	raw, _ := json.Marshal(data)
	if strings.Contains(string(raw), "secret-hash") || !strings.Contains(string(raw), `"pod_adoption"`) || !strings.Contains(string(raw), `"namespace":"team-a"`) {
		t.Errorf("audit data = %s", raw)
	}
	if len(newAdoptionTicketForTest(t)) != 43 {
		t.Error("ticket length")
	}
}

func newAdoptionTicketForTest(t *testing.T) string {
	t.Helper()
	ticket, hash, err := newAdoptionTicket(strings.NewReader(strings.Repeat("x", adoptionTicketBytes)))
	if err != nil || len(hash) != sha256.Size {
		t.Fatalf("newAdoptionTicket: %v %x", err, hash)
	}
	return ticket
}
