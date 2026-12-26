// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	gi = int64(1) << 30
	mi = int64(1) << 20
)

// fitRunner is a fakeRunner whose substrate has a quota to check: CheckFit answers fit.
type fitRunner struct {
	*fakeRunner
	fit    runner.Fit
	err    error
	asked  runner.Resources
	checks int
}

func (f *fitRunner) CheckFit(_ context.Context, res runner.Resources) (runner.Fit, error) {
	f.checks++
	f.asked = res
	return f.fit, f.err
}

func TestJudgeFit_Sentences(t *testing.T) {
	cpuMem := func(needCPU, leftCPU, hardCPU, needMem, leftMem, hardMem int64) []runner.QuotaAxis {
		return []runner.QuotaAxis{
			{Key: "requests.cpu", Need: needCPU, Left: leftCPU, Hard: hardCPU},
			{Key: "requests.memory", Need: needMem, Left: leftMem, Hard: hardMem},
		}
	}
	for _, tc := range []struct {
		name         string
		fit          runner.Fit
		wantRefusal  string
		wantWarnings []string
	}{
		{
			name: "empty quota list says nothing",
			fit:  runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped},
		},
		{
			name: "a quota with room says nothing",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "runs-quota", Axes: cpuMem(1500, 8000, 16000, 2*gi, 16*gi, 32*gi)},
			}},
		},
		{
			name: "a breach is refused and counts only the limits breached",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "runs-quota", Axes: cpuMem(2000, 1000, 4000, 4*gi, 2*gi, 8*gi)},
			}},
			wantRefusal: "this run needs 2 CPU, 4Gi memory, more than quota runs-quota has left (1 CPU, 2Gi memory). Stop a run, or ask your admin to raise the quota.",
		},
		{
			name: "the second of two applicable quotas decides",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "a-roomy", Axes: cpuMem(1500, 8000, 16000, 2*gi, 16*gi, 32*gi)},
				{Name: "b-tight", Axes: []runner.QuotaAxis{{Key: "pods", Need: 2, Left: 1, Hard: 10}}},
			}},
			wantRefusal: "this run needs 2 pods, more than quota b-tight has left (1 pod). Stop a run, or ask your admin to raise the quota.",
		},
		{
			name: "a limit axis says so",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "lim", Axes: []runner.QuotaAxis{{Key: "limits.cpu", Need: 2500, Left: 500, Hard: 4000}}},
			}},
			wantRefusal: "this run needs 2.5 CPU limit, more than quota lim has left (0.5 CPU limit). Stop a run, or ask your admin to raise the quota.",
		},
		{
			name: "near full warns at 90 percent and names the room left",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "runs-quota", Axes: cpuMem(1500, 2000, 8000, 3*gi, 4*gi, 16*gi)},
			}},
			wantWarnings: []string{"this run would fill quota runs-quota to 93% (0.5 CPU, 1Gi memory left after it) — later runs may be refused."},
		},
		{
			name: "89 percent does not warn",
			fit: runner.Fit{Quotas: runner.ReadOK, Quota: []runner.QuotaFit{
				{Name: "q", Axes: []runner.QuotaAxis{{Key: "pods", Need: 2, Left: 13, Hard: 100}}},
			}},
		},
		{
			name: "forbidden quota list is its own sentence",
			fit:  runner.Fit{Quotas: runner.ReadForbidden, Nodes: runner.ReadSkipped},
			wantWarnings: []string{
				"couldn't read this namespace's quotas (permission denied) — they are still enforced when the run starts."},
		},
		{
			name: "unavailable quota list is another",
			fit:  runner.Fit{Quotas: runner.ReadUnavailable, Nodes: runner.ReadSkipped},
			wantWarnings: []string{
				"couldn't read this namespace's quotas (unavailable) — they are still enforced when the run starts."},
		},
		{
			name: "forbidden node list says the check was skipped",
			fit:  runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadForbidden},
			wantWarnings: []string{
				"couldn't read node sizes (permission denied) — the node-size check was skipped."},
		},
		{
			name: "no node large enough",
			fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadOK,
				NodeShortfall: &runner.NodeShortfall{CPUMillis: 2000, MemoryBytes: 4 * gi}},
			wantWarnings: []string{
				"no node this run may be placed on is large enough for 2 CPU, 4Gi memory. It may wait unscheduled until one is."},
		},
		{
			name: "no node with that much disk",
			fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadOK,
				NodeShortfall: &runner.NodeShortfall{CPUMillis: 2000, MemoryBytes: 4 * gi, StorageBytes: 20 * gi}},
			wantWarnings: []string{
				"no node this run may be placed on is large enough for 2 CPU, 4Gi memory, 20Gi ephemeral storage. It may wait unscheduled until one is."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := judgeFit(tc.fit, false)
			if v.refusal != tc.wantRefusal {
				t.Errorf("refusal = %q, want %q", v.refusal, tc.wantRefusal)
			}
			if strings.Join(v.warnings, "\n") != strings.Join(tc.wantWarnings, "\n") {
				t.Errorf("warnings = %q, want %q", v.warnings, tc.wantWarnings)
			}
		})
	}
}

func TestRunFit_RunnerWithoutAFitToCheckSaysNothing(t *testing.T) {
	spec := types.RunPolicySpec{}
	if v := (&Server{}).runFit(context.Background(), spec, 0, false, false, nil); v.refusal != "" || v.warnings != nil {
		t.Fatalf("nil runner: %+v", v)
	}
	if v := (&Server{cfg: Config{Runner: &fakeRunner{}}}).runFit(context.Background(), spec, 0, false, false, nil); v.refusal != "" || v.warnings != nil {
		t.Fatalf("runner without a FitChecker: %+v", v)
	}
	unsupported := &fitRunner{fakeRunner: &fakeRunner{}, err: runner.ErrFitUnsupported}
	if v := (&Server{cfg: Config{Runner: unsupported}}).runFit(context.Background(), spec, 0, false, false, nil); v.refusal != "" || v.warnings != nil {
		t.Fatalf("ErrFitUnsupported: %+v", v)
	}
	broken := &fitRunner{fakeRunner: &fakeRunner{}, err: context.DeadlineExceeded}
	v := (&Server{cfg: Config{Runner: broken}}).runFit(context.Background(), spec, 0, false, false, nil)
	if v.refusal != "" || len(v.warnings) != 1 || !strings.Contains(v.warnings[0], "(unavailable)") {
		t.Fatalf("a failed check must be an advisory, never a refusal: %+v", v)
	}
}

// fitStore ends a run's detached launch at its first state claim: these tests are about the
// answer POST /runs gives, and a claim that does not apply makes dispatch stop and write one audit row.
type fitStore struct {
	*runCapAPIStore
	site types.SiteConfig
}

func (s *fitStore) GetSiteConfig(context.Context) (types.SiteConfig, error) { return s.site, nil }

func (*fitStore) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return false, nil
}

// fitServer is the POST /runs fixture of TestCreateRun_DeploymentCapRefusesBeforeTheMint with a
// runner that answers a fit.
func fitServer(t *testing.T, fit runner.Fit, cpuMillis, memMiB int) (*Server, *runCapAPIStore, *fitRunner, *harness) {
	t.Helper()
	h := newHarness(t)
	st := &runCapAPIStore{runWarnStore: &runWarnStore{capStore: &capStore{}}}
	fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: fit}
	cfg := baseTestConfig(h, &fitStore{runCapAPIStore: st})
	cfg.Runner = fr
	cfg.DefaultPolicy = types.RunPolicySpec{
		MinConfinementClass: types.CC2, AllowedDomains: []string{"api.anthropic.com"},
		Resources: &types.ResourceLimits{CPUMillis: cpuMillis, MemoryMiB: memMiB},
	}
	return New(cfg), st, fr, h
}

// TestCreateRun_QuotaBreachRefusesBeforeDispatch: a run the quota cannot hold is a 422 with the
// quota's sentence and writes no run row, no audit row and creates no sandbox; preflight answers
// the same 422; with room, both pass and preflight carries the advisories.
func TestCreateRun_QuotaBreachRefusesBeforeDispatch(t *testing.T) {
	breach := runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "runs-quota", Axes: []runner.QuotaAxis{{Key: "requests.cpu", Need: 2500, Left: 1000, Hard: 4000}}},
	}}
	srv, st, fr, h := fitServer(t, breach, 2000, 4096)
	// An org default disk and a policy that names none: dispatch will fill it, so both doors
	// must ask the quota for it (the ephemeral-storage axes).
	srv.cfg.Store.(*fitStore).site = ephemeralSite(10240, 0)
	const body = `{"agent":"claude-code","task":"t"}`
	const want = "this run needs 2.5 CPU, more than quota runs-quota has left (1 CPU). Stop a run, or ask your admin to raise the quota."

	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, body)
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonNamespaceQuotaExceeded {
		t.Fatalf("create: %d %q, want 422 %q (body %s)", w.Code, errorReason(w), reasonNamespaceQuotaExceeded, w.Body)
	}
	var got errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Error != want {
		t.Fatalf("create message = %q (%v), want %q", got.Error, err, want)
	}
	if st.created.ID != uuid.Nil {
		t.Fatal("a refused run wrote a run row")
	}
	if rows := h.audit.snapshot(); len(rows) != 0 {
		t.Fatalf("a refused run wrote audit rows: %+v", rows)
	}
	if fr.createCalls != 0 {
		t.Fatalf("a refused run created %d sandbox(es)", fr.createCalls)
	}
	// The check is asked the run's own size: the policy's CPU and memory, not a default.
	if fr.asked.CPUMillis != 2000 || fr.asked.MemoryMiB != 4096 {
		t.Fatalf("CheckFit asked %+v, want the run's 2000m/4096Mi", fr.asked)
	}
	if fr.asked.DiskMiB != 10240 {
		t.Fatalf("create asked the quota for %d MiB of disk, want the org default 10240", fr.asked.DiskMiB)
	}

	fr.asked = runner.Resources{}
	w = do(t, srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonNamespaceQuotaExceeded {
		t.Fatalf("preflight: %d %q, want the same 422 (body %s)", w.Code, errorReason(w), w.Body)
	}
	if fr.asked.DiskMiB != 10240 {
		t.Fatalf("preflight asked the quota for %d MiB of disk, want the org default 10240", fr.asked.DiskMiB)
	}

	// 2500m needed, 2800m left of 30000m: admitted, with the quota 99% used once the run is in.
	fr.fit = runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "runs-quota", Axes: []runner.QuotaAxis{{Key: "requests.cpu", Need: 2500, Left: 2800, Hard: 30000}}},
	}}
	w = do(t, srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight with room: %d %s", w.Code, w.Body)
	}
	var pf preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &pf); err != nil {
		t.Fatal(err)
	}
	if len(pf.Warnings) != 1 || !strings.HasPrefix(pf.Warnings[0], "this run would fill quota runs-quota to 99%") {
		t.Fatalf("preflight warnings = %q, want the near-full advisory", pf.Warnings)
	}

	w = do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, body)
	if w.Code != http.StatusCreated || st.created.ID == uuid.Nil {
		t.Fatalf("create with room: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "this run would fill quota runs-quota") {
		t.Fatalf("create's 201 omits the advisory: %s", w.Body)
	}
}

// TestQueueFitRefuses_CountsTheRunsExtras: promotion's fit check reads the waiting run's extras and asks about
// them, sizes and network only. A failed read is an error, so the run keeps its place, and the fit is not asked as if
// the run had none. A run that asked for no extras costs no read.
func TestQueueFitRefuses_CountsTheRunsExtras(t *testing.T) {
	fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped}}
	s := &Server{cfg: Config{Runner: fr, Store: containersStore{err: errors.New("db down")}}}
	withExtras := queuedLaunch{Request: json.RawMessage(`{"containers":[{"name":"db"}]}`)}
	if refused, err := s.queueFitRefuses(context.Background(), uuid.New(), withExtras); err == nil || refused {
		t.Fatalf("queueFitRefuses = %v, %v; want an error when the extras cannot be read", refused, err)
	}
	if fr.checks != 0 {
		t.Errorf("the fit was asked %d times without the run's extras", fr.checks)
	}
	if _, err := s.queueFitRefuses(context.Background(), uuid.New(), queuedLaunch{Request: json.RawMessage(`{}`)}); err != nil || fr.checks != 1 {
		t.Errorf("a run that asked for no extras: %v after %d fit checks; want no read of them", err, fr.checks)
	}
	s.cfg.Store = containersStore{cs: []types.RunExtraContainer{
		{Name: "db", Image: kernelImage, Command: []string{"serve"}, Network: types.ExtraNetworkProxied, CPUMillis: 200, MemoryMiB: 256},
		{Name: "side", Image: kernelImage, CPUMillis: 100, MemoryMiB: 128},
	}}
	refused, err := s.queueFitRefuses(context.Background(), uuid.New(), withExtras)
	want := []runner.ExtraContainer{{CPUMillis: 200, MemoryMiB: 256, Network: types.ExtraNetworkProxied}, {CPUMillis: 100, MemoryMiB: 128}}
	if err != nil || refused || !reflect.DeepEqual(fr.asked.Extras, want) {
		t.Errorf("queueFitRefuses = %v, %v, asked about %+v; want both extras' sizes", refused, err, fr.asked.Extras)
	}
}

// TestRunFit_AsksAboutTheRunsLifetimeCap: the substrate is told the run's own lifetime cap
// (zero for none), because a run with a cap carries a pod deadline and lands in a different
// quota scope.
func TestRunFit_AsksAboutTheRunsLifetimeCap(t *testing.T) {
	fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped}}
	s := &Server{cfg: Config{Runner: fr}}
	s.runFit(context.Background(), types.RunPolicySpec{}, 3*time.Hour, false, false, nil)
	if fr.asked.LifetimeCap != 3*time.Hour {
		t.Errorf("fit asked about a cap of %v, want 3h", fr.asked.LifetimeCap)
	}
	s.runFit(context.Background(), types.RunPolicySpec{}, 0, false, false, nil)
	if fr.asked.LifetimeCap != 0 {
		t.Errorf("fit asked about a cap of %v for a run with none, want 0", fr.asked.LifetimeCap)
	}
}

// A run that waits for a slot and needs more than is left now is not told it
// "would fill the quota to 130%" with a negative amount left (#2790): it queues.
func TestJudgeFit_WaitingRunOverTheLeftoverGetsNoNearFullWarning(t *testing.T) {
	fit := runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "runs-quota", Axes: []runner.QuotaAxis{{Key: "requests.cpu", Need: 3000, Left: 2000, Hard: 4000}}},
	}}
	if v := judgeFit(fit, true); v.refusal != "" || len(v.warnings) != 0 {
		t.Fatalf("a waiting run over the leftover must queue silently, got refusal=%q warnings=%q", v.refusal, v.warnings)
	}
	if v := judgeFit(fit, false); v.refusal == "" {
		t.Fatal("the same ask from a run that does not wait stays refused")
	}
}

// A quota whose hard limit is zero holds nothing: a run that waits for a slot and needs any of it can never fit, so
// it is refused with the never-fits sentence rather than queued behind a ceiling of zero.
func TestJudgeFit_WaitingRunOverAZeroHardLimitIsRefused(t *testing.T) {
	fit := runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "frozen", Axes: []runner.QuotaAxis{{Key: "pods", Need: 2, Left: 0, Hard: 0}}},
	}}
	if v := judgeFit(fit, true); v.refusal != quotaNeverFitsReason("frozen", fit.Quota[0].Axes) {
		t.Fatalf("a waiting run over a hard limit of zero: refusal %q, want the never-fits sentence", v.refusal)
	}
}

// An Azure-gated run's proxy gets runner.AzureProxyMemoryMiB, so the fit is asked about that proxy:
// a chosen Azure Foundry provider on the run or on any of its harnesses marks it, and nothing else does.
func TestRunFit_AsksAboutAnAzureGatedProxy(t *testing.T) {
	fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped}}
	s := &Server{cfg: Config{Runner: fr}}
	s.runFit(context.Background(), types.RunPolicySpec{}, 0, true, false, nil)
	if !fr.asked.ProxyAzure {
		t.Error("the fit was not told the run's proxy is Azure-gated")
	}
	azure := runProviderChoice{chosen: true, provider: types.ModelProvider{Kind: types.ModelProviderAzureFoundry}}
	key := runProviderChoice{chosen: true, provider: types.ModelProvider{Kind: types.ModelProviderAnthropicSubscription}}
	unchosen := runProviderChoice{provider: types.ModelProvider{Kind: types.ModelProviderAzureFoundry}}
	for _, tc := range []struct {
		name      string
		primary   runProviderChoice
		harnesses []harnessChoice
		want      bool
	}{
		{"azure primary", azure, nil, true},
		{"azure on an included harness", key, []harnessChoice{{harness: "codex", choice: azure}}, true},
		{"no azure", key, []harnessChoice{{harness: "codex", choice: key}}, false},
		{"azure not chosen", unchosen, nil, false},
	} {
		if got := runProxyAzure(tc.primary, tc.harnesses); got != tc.want {
			t.Errorf("%s: runProxyAzure = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The fit is told which RuntimeClass the agent pod runs under: the run's enforced class, CC3 for a VM
// whatever class it named, and none for the queue's promotion (runFit).
func TestRunFit_PassesTheEnforcedClass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enforced types.ConfinementClass
		machine  string
		want     types.ConfinementClass
	}{
		{"a CC3 run", types.CC3, "", types.CC3},
		{"a Linux VM run that named CC1", types.CC1, "linux_vm", types.CC3},
		{"a macOS VM run", types.CC1, "macos_vm", types.CC3},
		{"a CC1 container run", types.CC1, "container", types.CC1},
		{"a CC2 run", types.CC2, "", types.CC2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fitClass(tc.enforced, tc.machine); got != tc.want {
				t.Errorf("fitClass = %q, want %q", got, tc.want)
			}
			fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped}}
			s := &Server{cfg: Config{Runner: fr}}
			w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
			if _, refused := s.refuseRunFit(w, r, types.RunPolicySpec{}, tc.enforced, tc.machine, 0, false, false, nil); refused {
				t.Fatalf("refused: %s", w.Body)
			}
			if fr.asked.ConfinementClass != tc.want {
				t.Errorf("the fit was asked about class %q, want %q", fr.asked.ConfinementClass, tc.want)
			}
		})
	}
	fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped}}
	(&Server{cfg: Config{Runner: fr}}).runFit(context.Background(), types.RunPolicySpec{}, 0, false, false, nil)
	if fr.asked.ConfinementClass != "" {
		t.Errorf("runFit asked about class %q, want none", fr.asked.ConfinementClass)
	}
}

// The quota fit reads the runs namespace of this control plane's own executors, so only a run bound for
// one is judged by it. A run bound for a registered runner (a person's own or an organization's) is neither
// refused on a full local quota nor told the local quota is nearly full: its runner's own admission decides.
func TestStepRunFit_JudgesOnlyARunOnAnOwnExecutor(t *testing.T) {
	full := runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "runs-quota", Axes: []runner.QuotaAxis{{Key: "requests.cpu", Need: 2500, Left: 1000, Hard: 2000}}},
	}}
	room := runner.Fit{Quotas: runner.ReadOK, Nodes: runner.ReadSkipped, Quota: []runner.QuotaFit{
		{Name: "runs-quota", Axes: []runner.QuotaAxis{{Key: "requests.cpu", Need: 2500, Left: 2800, Hard: 30000}}},
	}}
	rid := uuid.New()
	onRunner := runPlacement{pooled: true, placement: types.PlacementLocal, eligible: []poolTarget{{id: rid.String(), runnerID: &rid}}, runnersOffered: true}
	onExecutor := runPlacement{pooled: true, placement: types.PlacementRemote, eligible: []poolTarget{{id: "k8s", executor: "k8s"}}}
	eitherKind := onExecutor
	eitherKind.runnersOffered = true
	noLocal := eitherKind
	noLocal.noLocal = true
	for _, tc := range []struct {
		name    string
		fit     runner.Fit
		req     createRunRequest
		place   runPlacement
		queued  bool
		judged  bool
		refused bool
		warned  bool
	}{
		{"full quota, a pooled run on a registered runner", full, createRunRequest{}, onRunner, false, false, false, false},
		{"full quota, a waiting run its pool may bind to a registered runner", full, createRunRequest{}, eitherKind, true, false, false, false},
		{"full quota, an unpooled run on the person's runner", full, createRunRequest{Placement: types.PlacementLocal}, runPlacement{}, false, false, false, false},
		{"full quota, a pooled run on an own executor", full, createRunRequest{}, onExecutor, false, true, true, false},
		{"full quota, a run of a pool that also has registered runners, placed on an own executor", full, createRunRequest{}, eitherKind, false, true, true, false},
		{"full quota, a waiting run its own runners were ruled out for", full, createRunRequest{}, noLocal, true, true, true, false},
		{"full quota, an unpooled run", full, createRunRequest{}, runPlacement{}, false, true, true, false},
		{"room, a pooled run on a registered runner", room, createRunRequest{}, onRunner, false, false, false, false},
		{"room, a pooled run on an own executor", room, createRunRequest{}, onExecutor, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fitRunner{fakeRunner: &fakeRunner{}, fit: tc.fit}
			s := &Server{cfg: Config{Runner: fr}}
			w := httptest.NewRecorder()
			req := tc.req
			f := &runFold{w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil), req: &req, place: tc.place, queued: tc.queued}
			ok := s.stepRunFit(f, &foldRecorder{})
			if judged := fr.checks > 0; judged != tc.judged {
				t.Fatalf("fit asked = %v, want %v", judged, tc.judged)
			}
			if refused := !ok; refused != tc.refused {
				t.Fatalf("refused = %v, want %v (%d %s)", refused, tc.refused, w.Code, w.Body)
			}
			if tc.refused && (w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonNamespaceQuotaExceeded) {
				t.Fatalf("refusal: %d %q, want 422 %q", w.Code, errorReason(w), reasonNamespaceQuotaExceeded)
			}
			if warned := len(f.fitWarnings) > 0; warned != tc.warned {
				t.Fatalf("fit warnings = %q, want any = %v", f.fitWarnings, tc.warned)
			}
		})
	}
}

// The queue's promotion asks the quota only when no registered runner can take the run: one that can may
// start there, which this quota does not hold.
func TestQueueRoom_FitJudgedOnlyWithoutARegisteredRunner(t *testing.T) {
	rid := uuid.New()
	for _, tc := range []struct {
		name string
		room queueRoom
		want bool
	}{
		{"own executors only", queueRoom{remotes: []string{"k8s"}}, true},
		{"no candidate", queueRoom{}, true},
		{"registered runners only", queueRoom{runners: []uuid.UUID{rid}}, false},
		{"both kinds", queueRoom{runners: []uuid.UUID{rid}, remotes: []string{"k8s"}}, false},
	} {
		if got := tc.room.fitJudged(); got != tc.want {
			t.Errorf("%s: fitJudged = %v, want %v", tc.name, got, tc.want)
		}
	}
}
