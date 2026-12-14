// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testfloor"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// classify* pure state-mapping tables

// testControlPlaneURL stands in for s.cfg.ControlPlaneURL across classify*
// tests that don't care about its exact value, and is asserted verbatim by
// the ones that do (the timed_out detail names it).
const testControlPlaneURL = "http://wardyn.wardyn.svc.cluster.local:8080"

// probeHostsLabel is the human-readable host list connection-level failure
// details embed; payload-claim details (reached/intercepted) name the full
// endpoints (proxyProbeEndpointsLabel) instead.
var probeHostsLabel = strings.Join(proxyProbeHosts, ", ")

// builtinSubject is the proxyProbeSubject the handler builds for the default
// multi-target check, chained through an upstream.
var builtinSubject = proxyProbeSubject{
	endpoints: proxyProbeEndpointsLabel,
	hosts:     probeHostsLabel,
	upstream:  "http://proxy.corp:3128",
}

func TestClassifyProxyProbe(t *testing.T) {
	cases := []struct {
		name       string
		res        probeRunResult
		wantState  string
		wantDetail string
		// what the detail must name -- the full endpoints for a payload
		// claim, the hosts for a connection-level failure.
		wantNames string
	}{
		{"reached names endpoints and the payload check",
			probeRunResult{hasExitCode: true, exitCode: 0, elapsed: 250 * time.Millisecond}, "reached", "payloads matched", proxyProbeEndpointsLabel},
		{"blocked with a real curl error, never a generic string",
			probeRunResult{hasExitCode: true, exitCode: 7}, "blocked", "connection refused", probeHostsLabel},
		{"blocked: DNS", probeRunResult{hasExitCode: true, exitCode: 6}, "blocked", "DNS resolution failed", probeHostsLabel},
		{"blocked: TLS", probeRunResult{hasExitCode: true, exitCode: 35}, "blocked", "TLS handshake failed", probeHostsLabel},
		{"blocked: unmapped code still names the real number, not a generic label",
			probeRunResult{hasExitCode: true, exitCode: 99}, "blocked", "curl exit code 99", probeHostsLabel},
		{"incomplete probe (timeout/launch failure) is blocked, not a distinct state",
			probeRunResult{incompleteReason: "did not finish within 50s"}, "blocked", "did not finish within 50s", probeHostsLabel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifyProxyProbe(c.res, builtinSubject, testControlPlaneURL)
			if got.State != c.wantState {
				t.Errorf("state = %q, want %q (detail=%q)", got.State, c.wantState, got.Detail)
			}
			if !strings.Contains(got.Detail, c.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", got.Detail, c.wantDetail)
			}
			if !strings.Contains(got.Detail, c.wantNames) {
				t.Errorf("detail = %q, want it to name what was probed (%s)", got.Detail, c.wantNames)
			}
			if got.Via != "proxy" {
				t.Errorf("via = %q, want proxy (an upstream was configured)", got.Via)
			}
		})
	}
}

func TestClassifyRedirectProbe(t *testing.T) {
	const to, from = "artifactory.corp", "registry.npmjs.org"
	cases := []struct {
		name       string
		res        probeRunResult
		wantState  string
		wantDetail string
	}{
		{"reached: mirror up, public host correctly blocked",
			probeRunResult{hasExitCode: true, exitCode: 0}, "reached", to},
		{"bypass: mirror up AND public host still directly reachable",
			probeRunResult{hasExitCode: true, exitCode: redirectProbeBypassCode}, "bypass", "not enforced"},
		{"blocked: the mirror itself is unreachable, real error surfaced",
			probeRunResult{hasExitCode: true, exitCode: 28}, "blocked", "connection timed out"},
		{"incomplete probe (timeout/launch failure) is blocked",
			probeRunResult{incompleteReason: "boom"}, "blocked", "boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifyRedirectProbe(c.res, to, from, testControlPlaneURL)
			if got.State != c.wantState {
				t.Errorf("state = %q, want %q (detail=%q)", got.State, c.wantState, got.Detail)
			}
			if !strings.Contains(got.Detail, c.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", got.Detail, c.wantDetail)
			}
		})
	}
}

// TestClassifyRedirectProbe_EveryStateCarriesElapsed pins what hoisting
// ElapsedMS out of the six return sites bought: elapsed_ms is set on EVERY
// verdict, not on the arms whoever added one remembered. Both consumers read
// it unconditionally -- the console renders it beside the state, and
// handleTestSiteConfigRedirect records it in the site_config.redirect.test
// audit event -- so an arm that silently omitted it would read as "0 ms" in
// both places with nothing red.
func TestClassifyRedirectProbe_EveryStateCarriesElapsed(t *testing.T) {
	const elapsed = 1234 * time.Millisecond
	cases := []struct {
		name      string
		res       probeRunResult
		wantState string
	}{
		{"reached", probeRunResult{hasExitCode: true, exitCode: 0}, "reached"},
		{"bypass", probeRunResult{hasExitCode: true, exitCode: redirectProbeBypassCode}, "bypass"},
		{"blocked (curl exit code)", probeRunResult{hasExitCode: true, exitCode: 28}, "blocked"},
		{"timed_out", probeRunResult{timedOut: true, agentStatus: "RUNNING"}, "timed_out"},
		{"not_run", probeRunResult{neverRan: true, incompleteReason: "image pull failed"}, "not_run"},
		{"blocked (no exit code at all)", probeRunResult{incompleteReason: "no exit code"}, "blocked"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.res.elapsed = elapsed
			got := classifyRedirectProbe(c.res, "artifactory.corp", "registry.npmjs.org", testControlPlaneURL)
			if got.State != c.wantState {
				t.Fatalf("state = %q, want %q (detail=%q)", got.State, c.wantState, got.Detail)
			}
			if got.ElapsedMS != elapsed.Milliseconds() {
				t.Errorf("elapsed_ms = %d, want %d", got.ElapsedMS, elapsed.Milliseconds())
			}
		})
	}
}

// bypass must never be reachable via a passed-through curl code: it is only
// ever produced by the script's own explicit `exit 250`, so classify must key
// on the sentinel exactly, and a run that never got an exit code at all must
// never be misread as bypass.
func TestClassifyRedirectProbe_BypassNeverInferred(t *testing.T) {
	got := classifyRedirectProbe(probeRunResult{incompleteReason: "sandbox never started"}, "to.example", "from.example", testControlPlaneURL)
	if got.State == "bypass" {
		t.Fatalf("an incomplete probe (no exit code at all) must never be classified bypass; got %+v", got)
	}
}

// TestClassifyRedirectProbe_NotRun mirrors TestClassifyProxyProbe_NotRun for
// the redirect endpoint: a launch failure is not_run, never blocked.
func TestClassifyRedirectProbe_NotRun(t *testing.T) {
	got := classifyRedirectProbe(probeRunResult{neverRan: true, incompleteReason: "run.create: mint run identity: unavailable"}, "artifactory.corp", "registry.npmjs.org", testControlPlaneURL)
	if got.State != "not_run" {
		t.Fatalf("state = %q, want not_run (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "never ran") {
		t.Errorf("detail = %q, want it to say the probe never ran", got.Detail)
	}
}

// TestClassifyRedirectProbe_TimedOut is the redirect-endpoint half of the
// 0.6.6 fix: a wait that expired AFTER run.exec already succeeded must never
// read as a network verdict (blocked) or a launch failure (not_run) — it is
// its own state, naming the agent status at the deadline and the control
// plane URL to check.
func TestClassifyRedirectProbe_TimedOut(t *testing.T) {
	got := classifyRedirectProbe(probeRunResult{timedOut: true, agentStatus: "RUNNING"}, "artifactory.corp", "registry.npmjs.org", testControlPlaneURL)
	if got.State != "timed_out" {
		t.Fatalf("state = %q, want timed_out (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "not a network verdict") {
		t.Errorf("detail = %q, want it to disclaim being a network verdict", got.Detail)
	}
	if !strings.Contains(got.Detail, "RUNNING") {
		t.Errorf("detail = %q, want it to name the observed agent status", got.Detail)
	}
	if !strings.Contains(got.Detail, testControlPlaneURL) {
		t.Errorf("detail = %q, want it to name the control plane URL to check", got.Detail)
	}
	// Both endpoints word this state with the SAME timedOutDetail, so the unit
	// is pinned from both: %d on a time.Duration renders nanoseconds ("within
	// 90000000000s", ~2853 years) and go vet accepts it, so the wrong unit
	// reaches the operator's screen through whichever endpoint is unpinned.
	if want := fmt.Sprintf("within %ds", int(siteConfigProbeWaitTimeout.Seconds())); !strings.Contains(got.Detail, want) {
		t.Errorf("detail = %q, want it to name the real budget %q", got.Detail, want)
	}
}

// TestRedirectProbeScript_HTTPErrorIsNotReached runs the actual
// redirectProbeScript text (not just classifyRedirectProbe's exit-code table)
// through a real shell+curl against a local server that answers the To probe
// with a plain HTTP 403 -- exactly what wardyn-proxy's own policy deny looks
// like, and what any mirror's auth failure looks like too. Without -f, curl
// treats a well-formed 403 response as a successful connection (exit 0) and
// never looks at the status line, so the script would fall through to its
// "From correctly failed" exit-0 branch once the From dial (an unroutable
// loopback port, refused instantly) also failed -- "reached" for a request
// that was actually denied. -f must turn that HTTP error into a curl failure
// (exit 22) that propagates out of the script unchanged.
func TestRedirectProbeScript_HTTPErrorIsNotReached(t *testing.T) {
	testfloor.Mark(t, "unit")
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not on PATH")
	}
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // wardyn-proxy's own deny shape: a plain HTTP error
	}))
	defer denied.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", redirectProbeScript)
	cmd.Env = append(cmd.Environ(),
		"WARDYN_PROBE_TO_URL="+denied.URL,
		// port 1 on loopback: refused instantly, never a real dial -- keeps this
		// test network-independent and fast regardless of which branch wins.
		"WARDYN_PROBE_FROM_URL=http://127.0.0.1:1",
	)
	_ = cmd.Run()
	exitCode := cmd.ProcessState.ExitCode()
	if exitCode != 22 {
		t.Fatalf("redirectProbeScript exit code = %d, want 22 (curl -f's HTTP-error code): "+
			"an HTTP 403 from To must classify as blocked, never as reached", exitCode)
	}
}

// TestProbeFailureDetail_RunCompleteFailureWithoutExitCodeIsNotReached: a
// run.complete failure event (the completion watcher's own Wait error or
// panic, see startCompletionWatcher in runs_lifecycle.go) carries no
// exit_code key at all. Decoding that into an int would default to 0 -- a
// clean exit that never happened -- and report the probe as "reached" for a
// run whose task result was never actually observed. Decoding into *int must
// leave hasExitCode false, and since the run did reach run.complete (only its
// own completion accounting failed), neverRan must stay false too.
func TestProbeFailureDetail_RunCompleteFailureWithoutExitCodeIsNotReached(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{"error": "wait: broken pipe"})},
	}
	srv := New(baseTestConfig(newHarness(t), ps))

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if res.hasExitCode {
		t.Fatalf("hasExitCode = true (exitCode=%d), want false: a run.complete failure event has no exit_code and must never read as a clean exit", res.exitCode)
	}
	if res.neverRan {
		t.Error("neverRan = true, want false: the run DID reach run.complete, only its own completion accounting failed")
	}
	if !strings.Contains(res.incompleteReason, "wait: broken pipe") {
		t.Errorf("incompleteReason = %q, want it to name the real error", res.incompleteReason)
	}
}

// TestProbeFailureDetail_LaunchFailureIsNeverRan is the complementary case: a
// failure event whose action is NOT run.complete (e.g. run.dispatch, when
// CreateSandbox itself failed) means the sandbox never got to running the
// probe's task at all.
func TestProbeFailureDetail_LaunchFailureIsNeverRan(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.dispatch", Outcome: "failure",
			Data: mustJSON(map[string]any{"error": "create sandbox: no space left on device"})},
	}
	srv := New(baseTestConfig(newHarness(t), ps))
	fastProbeWaits(t)

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if res.hasExitCode {
		t.Error("hasExitCode = true, want false: the sandbox never ran")
	}
	if !res.neverRan {
		t.Error("neverRan = false, want true: run.dispatch failing means the probe never got to running")
	}
}

// TestProbeFailureDetail_ExecNeverStartedIsNeverRan:
// a run.complete FAILURE event carrying exec_started:false (written by
// startCompletionWatcher's runner.ErrExecNeverStarted branch,
// runs_lifecycle.go — the k8s driver having already proven the agent exec
// container never started) must classify as neverRan, even though its own
// action IS run.complete — the one case the plain run.complete-vs-not rule
// gets wrong on its own.
func TestProbeFailureDetail_ExecNeverStartedIsNeverRan(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{
				"exec_started": false,
				"error":        "k8s: exec wait: agent container never started (CreateContainerConfigError: secret not found): runner: agent exec never started",
			})},
	}
	srv := New(baseTestConfig(newHarness(t), ps))

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if res.hasExitCode {
		t.Error("hasExitCode = true, want false: the exec never started")
	}
	if !res.neverRan {
		t.Error("neverRan = false, want true: exec_started:false means the task never ran, despite the event being run.complete")
	}
	if !strings.Contains(res.incompleteReason, "CreateContainerConfigError") {
		t.Errorf("incompleteReason = %q, want it to name the real reason", res.incompleteReason)
	}
}

// TestProbeFailureDetail_ExecNeverStartedKeepsTheRunsHint: the run.complete row of an agent exec that never started
// names only the step (runs_lifecycle.go), so the verdict reads the driver's reason from the run's own failure hint,
// which that watcher stamps before the row. Catches: the verdict losing the Waiting reason, and the hint read as a
// launch failure's, which would skip the wait for the row it belongs to.
func TestProbeFailureDetail_ExecNeverStartedKeepsTheRunsHint(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.runs[runID] = types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: execNeverStartedHint + "CreateContainerConfigError: secret not found"}
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{"exec_started": false, "error": auditStepWaitAgentExec})},
	}
	srv := New(baseTestConfig(newHarness(t), ps))

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if !res.neverRan {
		t.Error("neverRan = false, want true: exec_started:false means the task never ran")
	}
	if !strings.Contains(res.incompleteReason, "CreateContainerConfigError: secret not found") {
		t.Errorf("incompleteReason = %q, want the driver's reason from the run's hint", res.incompleteReason)
	}
}

func TestFindEgressRedirect(t *testing.T) {
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.npmjs.org", To: "artifactory.corp/npm", Ecosystem: "npm"},
	}}
	if _, ok := findEgressRedirect(sc, "REGISTRY.NPMJS.ORG"); !ok {
		t.Error("expected a case-insensitive match on the stored From")
	}
	if _, ok := findEgressRedirect(sc, "not-configured.example.com"); ok {
		t.Error("an unconfigured from must not resolve to any row (this IS the SSRF guard)")
	}
}

// fakes: a runner + a store that actually drive dispatchRun to completion
//
// Every other test fake in this package is a bespoke, minimal per-file type
// (fakeRunner in interactive_test.go, fkGrantStore/raceStore/bootReconcileStore
// elsewhere) rather than one shared do-everything fake. These two follow the
// same convention, implementing exactly what runSiteConfigProbe's dispatch
// path touches for a minimal (no Bedrock/Secrets/subscription) policy.

// probeFakeRunner is a runner.Runner whose Wait is scriptable: either returns
// a configured exit code promptly, or blocks until its ctx is done (to drive
// the timeout/reclaim path without a real 50s wait).
type probeFakeRunner struct {
	mu        sync.Mutex
	exitCode  int
	block     bool
	createErr error
	stopCalls int
	killCalls int
	// capsClasses/capsErr override Capabilities' default single-CC1 answer --
	// nil classes + nil err still yields [CC1]; a non-nil capsErr or an empty
	// (non-nil) capsClasses slice drives the errProbeNoRunner path.
	capsClasses []types.ConfinementClass
	capsErr     error
	// sessionRecording feeds Capabilities().SessionRecording -- default false
	// matches most probeFakeRunner tests (which don't care); the
	// probeRecordingWarning tests set it true to drive that check.
	sessionRecording bool
	// lastImage/lastClass record what runSiteConfigProbe actually dispatched,
	// for tests asserting it picked the runner's own advertised class
	// (bestClass) rather than the operator's confinement floor.
	lastImage string
	lastClass types.ConfinementClass
	lastSpec  runner.SandboxSpec
}

func (r *probeFakeRunner) Name() string { return "probe-fake" }
func (r *probeFakeRunner) Capabilities(context.Context) (runner.Capabilities, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capsErr != nil {
		return runner.Capabilities{}, r.capsErr
	}
	classes := r.capsClasses
	if classes == nil {
		classes = []types.ConfinementClass{types.CC1}
	}
	return runner.Capabilities{Driver: "probe-fake", ConfinementClasses: classes, SessionRecording: r.sessionRecording}, nil
}
func (r *probeFakeRunner) CreateSandbox(_ context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastImage, r.lastClass, r.lastSpec = spec.Image, spec.ConfinementClass, spec
	if r.createErr != nil {
		return runner.Sandbox{}, r.createErr
	}
	return runner.Sandbox{Ref: "probe-" + spec.RunID.String(), Driver: "probe-fake", EnforcedClass: spec.ConfinementClass}, nil
}
func (r *probeFakeRunner) Exec(context.Context, string, []string) (string, error) {
	return "exec-1", nil
}
func (r *probeFakeRunner) Wait(ctx context.Context, _ string) (int, error) {
	r.mu.Lock()
	block, code := r.block, r.exitCode
	r.mu.Unlock()
	if block {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return code, nil
}
func (r *probeFakeRunner) Attach(context.Context, string, runner.AttachOptions) (runner.Session, error) {
	return nil, context.Canceled
}
func (r *probeFakeRunner) ExecStream(context.Context, string, runner.ExecSpec) (*runner.ExecSession, error) {
	return nil, runner.ErrExecStreamUnsupported
}
func (r *probeFakeRunner) Status(context.Context, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (r *probeFakeRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (r *probeFakeRunner) StopSandbox(context.Context, string) error {
	r.mu.Lock()
	r.stopCalls++
	r.mu.Unlock()
	return nil
}
func (r *probeFakeRunner) KillSandbox(context.Context, string) error {
	r.mu.Lock()
	r.killCalls++
	r.mu.Unlock()
	return nil
}
func (r *probeFakeRunner) stops() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopCalls
}
func (r *probeFakeRunner) dispatched() (image string, class types.ConfinementClass) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastImage, r.lastClass
}

// probeStore is BOTH the store.Store (dispatch's persistence seam) and the
// audit.Recorder (Config.Audit) a probe run needs, backed by the SAME
// in-memory event slice -- exactly like production, where the innermost audit
// writer and the store that answers QueryAuditEvents are the same Postgres
// table. Without sharing them, probeFailureDetail's read-back of its own
// run.complete event would never see what s.recordAudit just wrote.
// ListGrantsByRun is the grants the probe wrote, which brokeredPATGrantIDs reads.
func (s *probeStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.CredentialGrant(nil), s.grants...), nil
}

type probeStore struct {
	unsupportedRunStore
	mu     sync.Mutex
	runs   map[uuid.UUID]types.AgentRun
	events []types.AuditEvent
	grants []types.CredentialGrant
	cfg    types.SiteConfig
}

func newProbeStore(cfg types.SiteConfig) *probeStore {
	return &probeStore{runs: map[uuid.UUID]types.AgentRun{}, cfg: cfg}
}

func (s *probeStore) CreateRun(_ context.Context, r types.AgentRun) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[r.ID] = r
	return r, nil
}
func (s *probeStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return types.AgentRun{}, store.ErrNotFound
	}
	return r, nil
}
func (s *probeStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok || r.State != from {
		return false, nil
	}
	r.State = to
	s.runs[id] = r
	return true, nil
}
func (s *probeStore) SetSandboxRef(_ context.Context, id uuid.UUID, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[id]
	r.SandboxRef = ref
	s.runs[id] = r
	return nil
}
func (s *probeStore) SetRunDiskMiB(context.Context, uuid.UUID, int) error { return nil }
func (s *probeStore) SetRunAgentExecID(_ context.Context, id uuid.UUID, execID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[id]
	r.AgentExecID = execID
	s.runs[id] = r
	return nil
}

// CreateGrant records the eligibility rows an integration probe persists so
// its credential can be resolved proxy-side (probeInjections) — the same write
// a real run's persistRunGrants makes.
func (s *probeStore) CreateGrant(_ context.Context, g types.CredentialGrant) (types.CredentialGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grants = append(s.grants, g)
	return g, nil
}
func (s *probeStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, nil
}
func (s *probeStore) QueryAuditEvents(_ context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AuditEvent
	for _, ev := range s.events {
		if ev.RunID != nil && *ev.RunID == runID {
			out = append(out, ev)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *probeStore) Record(_ context.Context, ev types.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}
func (s *probeStore) actionEvents(action string) []types.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AuditEvent
	for _, ev := range s.events {
		if ev.Action == action {
			out = append(out, ev)
		}
	}
	return out
}
func (s *probeStore) runCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runs)
}
func (s *probeStore) soleRunState() types.RunState {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		return r.State
	}
	return ""
}
func (s *probeStore) soleRun() types.AgentRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		return r
	}
	return types.AgentRun{}
}

// newProbeHarness builds a Server whose Store AND Audit are the same
// probeStore (see its doc comment) and whose Runner is fr (nil is a valid,
// meaningful choice -- it drives the no_runner path exactly like a headless
// control plane).
func newProbeHarness(t *testing.T, siteCfg types.SiteConfig, fr runner.Runner) (*Server, *probeStore) {
	t.Helper()
	fastProbeWaits(t)
	h := newHarness(t)
	ps := newProbeStore(siteCfg)
	cfg := baseTestConfig(h, ps)
	cfg.Audit = ps
	cfg.Runner = fr
	return New(cfg), ps
}

// fastProbeWaits shrinks, for one test, the two cadences every probe through a
// fake runner otherwise waits out once: waitForRunTerminal's tick and the
// audit-trail settle (probeFailureDetail). A test that times the settle itself
// sets its own values after this.
func fastProbeWaits(t *testing.T) {
	t.Helper()
	poll, tries, interval := waitForRunTerminalPollInterval, probeTrailSettleTries, probeTrailSettleInterval
	waitForRunTerminalPollInterval, probeTrailSettleTries, probeTrailSettleInterval = 5*time.Millisecond, 20, 10*time.Millisecond
	t.Cleanup(func() {
		waitForRunTerminalPollInterval, probeTrailSettleTries, probeTrailSettleInterval = poll, tries, interval
	})
}

// TestProbePollCadence_ProductionValuesUnchanged pins what fastProbeWaits
// shrinks: the probe's own cadence is untouched outside a test.
func TestProbePollCadence_ProductionValuesUnchanged(t *testing.T) {
	if waitForRunTerminalPollInterval != 500*time.Millisecond || probeTrailSettleTries != 10 || probeTrailSettleInterval != 200*time.Millisecond {
		t.Fatalf("probe cadence = %v tick, %d x %v settle; want the production 500ms, 10 x 200ms",
			waitForRunTerminalPollInterval, probeTrailSettleTries, probeTrailSettleInterval)
	}
}

func redirectSiteConfig() types.SiteConfig {
	return types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.npmjs.org", To: "artifactory.corp/npm", Ecosystem: "npm"},
	}}
}

func decodeProbeResponse(t *testing.T, body string) siteConfigProbeResponse {
	t.Helper()
	var got siteConfigProbeResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode response: %v (body %q)", err, body)
	}
	return got
}

// test-proxy

func TestHandleTestSiteConfigProxy_Reached(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "reached" {
		t.Errorf("state = %q, want reached (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, proxyProbeEndpointsLabel) || !strings.Contains(got.Detail, "payloads matched") {
		t.Errorf("detail = %q, want it to name %s and claim the payload check", got.Detail, proxyProbeEndpointsLabel)
	}
	if got.Via != "proxy" || got.Custom || got.Intercepted {
		t.Errorf("qualifiers = via:%q custom:%v intercepted:%v, want a plain via-proxy reached", got.Via, got.Custom, got.Intercepted)
	}

	events := ps.actionEvents("site_config.proxy.test")
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 site_config.proxy.test audit event, got %d", len(events))
	}
	if events[0].Outcome != "success" {
		t.Errorf("audit outcome = %q, want success", events[0].Outcome)
	}
	var data map[string]any
	_ = json.Unmarshal(events[0].Data, &data)
	if data["target_host"] != probeHostsLabel {
		t.Errorf("audit target_host = %v, want %s", data["target_host"], probeHostsLabel)
	}
	if data["state"] != "reached" {
		t.Errorf("audit state = %v, want reached", data["state"])
	}
}

func TestHandleTestSiteConfigProxy_BlockedWithRealError(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 7} // curl: connection refused
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (blocked is still a definite answer); body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "blocked" {
		t.Errorf("state = %q, want blocked", got.State)
	}
	if !strings.Contains(got.Detail, "connection refused") {
		t.Errorf("detail = %q, want the REAL curl error (connection refused), never a generic string", got.Detail)
	}
}

// TestHandleTestSiteConfigProxy_UnresolvableUpstreamIsNamedNotRun: an
// https:// upstream_proxy_url (a row written before validateSiteConfig's
// http-only gate existed — the store fixture below bypasses that gate on
// purpose, to model exactly that) cannot be used by resolveRunUpstreamProxy,
// so dispatch refuses the probe's run as it refuses any run. The probe must
// not read UpstreamProxyURL straight off stored config and claim a chain, and
// its verdict must name the unresolved upstream, not a sandbox that could not
// start.
func TestHandleTestSiteConfigProxy_UnresolvableUpstreamIsNamedNotRun(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0}
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "https://proxy.corp:8443"}, fr)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "blocked" {
		t.Fatalf("state = %q, want blocked: the run is refused for the unresolved upstream; detail=%s", got.State, got.Detail)
	}
	if strings.Contains(got.Detail, "chained to") || strings.Contains(got.Detail, "says nothing about your proxy") {
		t.Errorf("detail = %q, must neither claim a chain nor read as a launch failure", got.Detail)
	}
	if !strings.Contains(got.Detail, "upstream proxy could not be resolved") || !strings.Contains(got.Detail, "https") {
		t.Errorf("detail = %q, want it to name the unresolved upstream proxy and why (https not supported)", got.Detail)
	}
}

// TestHandleTestSiteConfigProxy_UnresolvableSecretRefIsNamedNotRun is the
// sibling case to the https:// one above: a configured
// upstream_proxy_secret_ref that names no actually stored secret (no secret
// store wired at all here -- the simplest way to make it unresolvable) must
// not report state=reached either, and its verdict names the unresolved upstream.
func TestHandleTestSiteConfigProxy_UnresolvableSecretRefIsNamedNotRun(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0}
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxySecretRef: "corp-proxy-url"}, fr)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "blocked" {
		t.Fatalf("state = %q, want blocked: an unresolvable secret ref refuses the probe's run; detail=%s", got.State, got.Detail)
	}
	if strings.Contains(got.Detail, "chained to") || strings.Contains(got.Detail, "says nothing about your proxy") {
		t.Errorf("detail = %q, must neither claim a chain nor read as a launch failure", got.Detail)
	}
	if !strings.Contains(got.Detail, "upstream proxy could not be resolved") || !strings.Contains(got.Detail, "no secret store") {
		t.Errorf("detail = %q, want it to name the unresolved upstream proxy and why (no secret store)", got.Detail)
	}
}

func TestHandleTestSiteConfigProxy_NoUpstreamConfiguredStillProbes(t *testing.T) {
	// An unconfigured proxy is the COMMON case, not an error. The operator's
	// real question -- can a sandbox reach the internet from this host? -- is
	// worth answering either way, and refusing to run made the button useless
	// on exactly the hosts where nothing is wrong yet.
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "reached" {
		t.Errorf("state = %q, want reached", got.State)
	}
	// It must NOT claim a proxy it never chained through — the direct wording
	// says so outright (T.TEST_OK_DIRECT), and the via qualifier is the
	// machine-readable form of the same fact.
	if !strings.Contains(got.Detail, "No proxy is configured and none was needed") {
		t.Errorf("detail = %q, want the direct-path wording", got.Detail)
	}
	if got.Via != "direct" {
		t.Errorf("via = %q, want direct", got.Via)
	}
	if ps.runCount() != 1 {
		t.Errorf("runCount = %d, want 1 -- the probe must actually launch", ps.runCount())
	}
}

func TestHandleTestSiteConfigProxy_CustomURL(t *testing.T) {
	// The escape for a host with no public internet: point the probe at
	// something it CAN reach. Without this a hard gate would trap an
	// internal-only deployment in setup forever.
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken,
		`{"url":"https://intranet.corp.internal/health"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "reached" {
		t.Fatalf("state = %q, want reached", got.State)
	}
	// It must NOT borrow the default targets' credibility: nothing verified the
	// body, so the detail claims only that the request COMPLETED (never
	// "payloads matched", never "Reached"), and the custom qualifier is set so
	// the UI renders its own caveat (T.CUSTOM_CAVEAT) and the weaker chip.
	if !strings.Contains(got.Detail, "completed") || strings.Contains(got.Detail, "payloads matched") || strings.Contains(got.Detail, "Reached") {
		t.Errorf("detail = %q, want the weaker request-completed claim only", got.Detail)
	}
	if !strings.Contains(got.Detail, "intranet.corp.internal/health") {
		t.Errorf("detail = %q, want it to name the custom endpoint", got.Detail)
	}
	if !got.Custom {
		t.Error("custom = false, want true — the UI keys its weaker-claim rendering off this")
	}
	if ps.runCount() != 1 {
		t.Errorf("runCount = %d, want 1", ps.runCount())
	}
}

func TestHandleTestSiteConfigProxy_CustomURLRejectsJunk(t *testing.T) {
	// An operator-only endpoint that dials a caller-named target still validates
	// it: same rules as any stored site-config URL. A shell metacharacter or a
	// non-http scheme never reaches the probe sandbox.
	for _, bad := range []string{
		"file:///etc/passwd",
		"https://evil.internal/$(id)",
		"not a url",
		"ftp://mirror.corp.internal",
		"https://host with spaces/x",
	} {
		fr := &probeFakeRunner{exitCode: 0}
		srv, ps := newProbeHarness(t, types.SiteConfig{}, fr)
		w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken,
			`{"url":`+mustQuote(bad)+`}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("url %q: code = %d, want 400", bad, w.Code)
		}
		if ps.runCount() != 0 {
			t.Errorf("url %q: launched %d probe sandboxes, want 0", bad, ps.runCount())
		}
	}
}

func TestClassifyProxyProbe_InterceptedIsBlockedNotReached(t *testing.T) {
	// The corporate-network state an exit-code-only probe scores as SUCCESS: a
	// block page or captive portal replies 200, so the connection "worked"
	// while egress is firmly shut. Now that a green probe UNLOCKS the setup
	// gate, calling this reached would wave an operator through a network that
	// cannot actually reach anything.
	got := classifyProxyProbe(probeRunResult{hasExitCode: true, exitCode: proxyProbeInterceptedCode}, builtinSubject, testControlPlaneURL)
	if got.State != "blocked" {
		t.Fatalf("state = %q, want blocked — an intercepted reply is NOT reachability", got.State)
	}
	if !got.Intercepted {
		t.Fatal("intercepted = false, want true — the UI renders this blocked flavor apart (different person to call, not a scarier error)")
	}
	if !strings.Contains(got.Detail, "captive portal") || !strings.Contains(got.Detail, "not actually open") {
		t.Errorf("detail = %q, want it to name interception and say egress is not open", got.Detail)
	}
	// The flag exists so no client string-matches; but the plain blocked case
	// must never set it — same verdict, different flavor, and only the real
	// sentinel exit may produce the flavor.
	if plain := classifyProxyProbe(probeRunResult{hasExitCode: true, exitCode: 7}, builtinSubject, testControlPlaneURL); plain.Intercepted {
		t.Error("a connection-level blocked must never read as intercepted")
	}
}

// TestClassifyProxyProbe_NotRun is I: a probe whose sandbox never got to
// running (neverRan, e.g. an image pull failure or a confinement class this
// host can't enforce) must classify as its own not_run state, distinct from
// blocked -- blocked means the probe DID run and observed a real network
// fact, and rendering a launch failure as "Blocked" (the classic corp-network
// state) sends the operator chasing a proxy problem that was never there.
func TestClassifyProxyProbe_NotRun(t *testing.T) {
	got := classifyProxyProbe(probeRunResult{neverRan: true, incompleteReason: "run.dispatch: create sandbox: no such image"}, builtinSubject, testControlPlaneURL)
	if got.State != "not_run" {
		t.Fatalf("state = %q, want not_run (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "never ran") || !strings.Contains(got.Detail, "no such image") {
		t.Errorf("detail = %q, want it to say the probe never ran and name the real reason", got.Detail)
	}
	if got.State == "blocked" {
		t.Error("a launch failure must never render as blocked")
	}
}

// TestClassifyProxyProbe_TimedOut: a wait that
// expired after run.exec already succeeded (the sandbox started and the task
// launched) must classify as its own `timed_out` state — never `blocked`
// (that claims a real network fact was observed) and never `not_run` (that
// claims the sandbox never got to running it, which is exactly wrong here).
func TestClassifyProxyProbe_TimedOut(t *testing.T) {
	got := classifyProxyProbe(probeRunResult{timedOut: true, agentStatus: "waiting: CreateContainerConfigError: image pull failed"}, builtinSubject, testControlPlaneURL)
	if got.State != "timed_out" {
		t.Fatalf("state = %q, want timed_out (detail=%q)", got.State, got.Detail)
	}
	if got.State == "blocked" || got.State == "not_run" {
		t.Error("a timed_out verdict must never collapse into blocked or not_run")
	}
	if !strings.Contains(got.Detail, "never reported completion") {
		t.Errorf("detail = %q, want it to say the run never reported completion", got.Detail)
	}
	// The BUDGET, not just the sentence: %d on a time.Duration renders
	// nanoseconds ("within 90000000000s", ~2853 years) and go vet accepts it,
	// so a substring match on the wording alone let the wrong unit ship to the
	// operator's screen (the console prints this detail verbatim).
	if want := fmt.Sprintf("within %ds", int(siteConfigProbeWaitTimeout.Seconds())); !strings.Contains(got.Detail, want) {
		t.Errorf("detail = %q, want it to name the real budget %q", got.Detail, want)
	}
	if !strings.Contains(got.Detail, "waiting: CreateContainerConfigError") {
		t.Errorf("detail = %q, want it to name the observed agent status", got.Detail)
	}
	if !strings.Contains(got.Detail, testControlPlaneURL) {
		t.Errorf("detail = %q, want it to name WARDYN_CONTROL_PLANE_URL's value", got.Detail)
	}
	if !strings.Contains(got.Detail, "WARDYN_CONTROL_PLANE_URL") {
		t.Errorf("detail = %q, want it to name the env var to check", got.Detail)
	}
}

func TestProxyProbeScript_ChecksBodyAndCoversEveryTarget(t *testing.T) {
	// Two invariants the script must keep, both load-bearing:
	//  1. every target's host is in the egress allowlist, or it fails as "DNS
	//     resolution failed" and reads as a real network fault;
	//  2. each target's expected BODY appears in the script — a probe that only
	//     looked at exit codes is the bug this replaced.
	if len(proxyProbeTargets) < 2 {
		t.Fatal("want at least two independent targets: one blocked endpoint must not fail the whole probe")
	}
	for _, tg := range proxyProbeTargets {
		h := hostrules.HostOf(tg.url)
		if !slices.Contains(proxyProbeHosts, h) {
			t.Errorf("target %s: host %q missing from the probe egress allowlist", tg.url, h)
		}
		if !strings.Contains(proxyProbeScript, tg.want) {
			t.Errorf("target %s: expected body %q never checked by the script", tg.url, tg.want)
		}
	}
	// github.com is exactly the wrong pick — orgs block it, and a false "no
	// internet" now gates setup.
	if strings.Contains(proxyProbeScript, "github") {
		t.Error("probe must not depend on github.com: plenty of orgs block it outright")
	}
}

func TestHandleTestSiteConfigProxy_EmptyBodyIsTheOrdinaryCall(t *testing.T) {
	// The UI POSTs with NO body (fetch sends none when there is nothing to
	// send). decodeStrict read that as io.EOF and 400'd every click with
	// "invalid JSON body: EOF" -- the endpoint takes no fields, so an absent
	// body is the normal shape, not a malformed one.
	fr := &probeFakeRunner{exitCode: 0}
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a body-less POST; body=%s", w.Code, w.Body.String())
	}
	if got := decodeProbeResponse(t, w.Body.String()); got.State != "reached" {
		t.Errorf("state = %q, want reached", got.State)
	}
}

func TestHandleTestSiteConfigProxy_NoRunner(t *testing.T) {
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, nil)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (no_runner is an honest state, not a transport failure); body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "no_runner" {
		t.Errorf("state = %q, want no_runner", got.State)
	}
	if got.Detail != "no runner configured, nothing to launch a probe with" {
		t.Errorf("detail = %q", got.Detail)
	}
	if ps.runCount() != 0 {
		t.Error("no_runner must never attempt to launch a sandbox")
	}
}

// TestHandleTestSiteConfigProxy_NoCapabilitiesIsNoRunner is the layer BEHIND
// s.cfg.Runner == nil: a runner that IS configured but errors describing
// itself (Capabilities) is the same honest no_runner state, not a 500 --
// there is nothing further this probe can do without knowing what the runner
// can even launch.
func TestHandleTestSiteConfigProxy_NoCapabilitiesIsNoRunner(t *testing.T) {
	fr := &probeFakeRunner{capsErr: errors.New("driver unavailable")}
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := decodeProbeResponse(t, w.Body.String()); got.State != "no_runner" {
		t.Errorf("state = %q, want no_runner", got.State)
	}
	if ps.runCount() != 0 {
		t.Error("a Capabilities error must never attempt to launch a sandbox")
	}
}

// TestHandleTestSiteConfigProxy_ConfinementFloorUnavailable is G1/I: a runner
// that advertises confinement classes but none the request can use (an empty
// slice — e.g. every class this host can enforce was filtered out upstream)
// must also read as no_runner, not a 500 or a misleading "blocked".
func TestHandleTestSiteConfigProxy_ConfinementFloorUnavailable(t *testing.T) {
	fr := &probeFakeRunner{capsClasses: []types.ConfinementClass{}}
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := decodeProbeResponse(t, w.Body.String()); got.State != "no_runner" {
		t.Errorf("state = %q, want no_runner (bestClass of an empty set is \"\")", got.State)
	}
	if ps.runCount() != 0 {
		t.Error("no usable class must never attempt to launch a sandbox")
	}
}

// TestHandleTestSiteConfigProxy_UsesBaseImage is H: the probe must dispatch
// the published agent-base image (a bare curl task, exec-mode, no coding
// agent), never "claude-code" -- that name resolves to a devcontainer harness
// image the project does not publish as a pullable tag, so the probe failed
// to even start on any host that had not already built it locally, and the
// failure read as a proxy problem it never was.
func TestHandleTestSiteConfigProxy_UsesBaseImage(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	image, class := fr.dispatched()
	if !strings.Contains(image, "agent-base") {
		t.Errorf("dispatched image = %q, want it to name agent-base", image)
	}
	if class != types.CC1 {
		t.Errorf("dispatched class = %q, want the runner's own advertised class (CC1 here), never the operator's floor", class)
	}
	// NON-VACUOUS, deliberately (0.7.8): the assertion above says "never the
	// operator's floor", but the harness sets no DefaultPolicy at all, so there
	// IS no floor to ignore and CC1 is simply what the runner advertises — it
	// would pass even if the probe started honouring a floor. Set one that
	// cannot be met and re-run: the probe must still dispatch CC1. This is the
	// line that fails if the probe is ever switched to
	// strongestAdvertisedAtOrAbove like the scan and sign-in lanes were.
	srv.cfg.DefaultPolicy.MinConfinementClass = types.CC3
	fr2 := &probeFakeRunner{exitCode: 0}
	srv2, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr2)
	srv2.cfg.DefaultPolicy.MinConfinementClass = types.CC3
	if w2 := do(t, srv2, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}"); w2.Code != http.StatusOK {
		t.Fatalf("with a CC3 floor: code = %d, want 200 — the probe is floor-blind by design; body=%s", w2.Code, w2.Body.String())
	}
	if _, class2 := fr2.dispatched(); class2 != types.CC1 {
		t.Errorf("with a CC3 floor the probe dispatched %q, want CC1 — the probe answers a host question "+
			"and takes the runner's own class; a floor it cannot meet must not change or refuse it", class2)
	}
	// The run's own Agent label must match what actually got
	// dispatched: the probe always runs "base", so a "claude-code"
	// default from newStepRun would mislabel it and compound into
	// agentImageCheck's misleading setup-readiness row.
	if got := ps.soleRun().Agent; got != "base" {
		t.Errorf("run.Agent = %q, want base (the probe never runs a coding agent)", got)
	}
}

// TestHandleTestSiteConfigProxy_LaunchFailureIsNotRun end-to-ends the
// createErr error-injection lane through the handler: a sandbox that never
// launches must classify as not_run, never a 500 and never "Blocked".
func TestHandleTestSiteConfigProxy_LaunchFailureIsNotRun(t *testing.T) {
	fr := &probeFakeRunner{createErr: errors.New("no such image: agent-base")}
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "not_run" {
		t.Errorf("state = %q, want not_run (detail=%q)", got.State, got.Detail)
	}
}

func TestHandleTestSiteConfigProxy_RejectsUnknownFields(t *testing.T) {
	fr := &probeFakeRunner{}
	srv, _ := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, `{"target":"https://evil.internal"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 for an unknown field (this endpoint accepts no caller-supplied target)", w.Code)
	}
}

// TestHandleTestSiteConfigProxy_NeverLogsCredentialedUpstreamURL is the
// explicit security assertion the task calls out: the upstream proxy URL may
// legitimately resolve from a secret carrying an embedded credential, and it
// must be resolved for the probe (dispatchRun's own resolveRunUpstreamProxy
// does that) but NEVER appear in this endpoint's own audit event or HTTP
// response -- only the fixed, non-secret target host this code chose to
// probe.
func TestHandleTestSiteConfigProxy_NeverLogsCredentialedUpstreamURL(t *testing.T) {
	const credentialedURL = "http://svc-account:hunter2-token@proxy.corp:3128"
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxySecretRef: "corp-proxy-url"}, fr)
	srv.cfg.Secrets = &memSecrets{m: map[string][]byte{"corp-proxy-url": []byte(credentialedURL)}}

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "hunter2-token") || strings.Contains(w.Body.String(), "svc-account") {
		t.Fatalf("response body leaks the credentialed upstream URL: %s", w.Body.String())
	}
	// The completion watcher outlives the response: it records run.complete and
	// tears down after the handler has read the verdict, and clearing the sandbox
	// ref is its last write. Wait for that so its events are checked too, then
	// read the trail under the store's lock.
	deadline := time.Now().Add(10 * time.Second)
	for ps.soleRun().SandboxRef != "" {
		if time.Now().After(deadline) {
			t.Fatal("the completion watcher never finished the probe run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ps.mu.Lock()
	events := append([]types.AuditEvent(nil), ps.events...)
	ps.mu.Unlock()
	for _, ev := range events {
		raw := string(ev.Data)
		if strings.Contains(raw, "hunter2-token") || strings.Contains(raw, "svc-account") {
			t.Fatalf("audit event %q leaks the credentialed upstream URL: %s", ev.Action, raw)
		}
	}
}

// test-redirect

func TestHandleTestSiteConfigRedirect_Reached(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, redirectSiteConfig(), fr)

	body := `{"from":"registry.npmjs.org","to":"artifactory.corp/npm"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "reached" {
		t.Errorf("state = %q, want reached (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "artifactory.corp") || !strings.Contains(got.Detail, "registry.npmjs.org") {
		t.Errorf("detail = %q, want both hosts named", got.Detail)
	}

	events := ps.actionEvents("site_config.redirect.test")
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 site_config.redirect.test audit event, got %d", len(events))
	}
	var data map[string]any
	_ = json.Unmarshal(events[0].Data, &data)
	if data["to_host"] != "artifactory.corp" || data["from_host"] != "registry.npmjs.org" {
		t.Errorf("audit data = %+v, want to_host/from_host set from the STORED row", data)
	}
}

// The redirect Test presents the row's token the way a run does: dispatch authors the
// row's proxy-side injection, its port-qualified MITM entry and egress entry, and the
// sandbox, the response and the audit trail never hold the token itself (#2450).
func TestHandleTestSiteConfigRedirect_PresentsTheRowsToken(t *testing.T) {
	const tokenValue = "s3cr3t-mirror-token"
	fr := &probeFakeRunner{exitCode: 0}
	srv, ps := newProbeHarness(t, types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.npmjs.org", To: "https://artifactory.corp/npm", Ecosystem: "npm", TokenSecretRef: "npm-mirror-token"},
	}}, fr)
	srv.cfg.Secrets = &memSecrets{m: map[string][]byte{"npm-mirror-token": []byte(tokenValue)}}

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, `{"from":"registry.npmjs.org"}`)
	if got := decodeProbeResponse(t, w.Body.String()); w.Code != http.StatusOK || got.State != "reached" {
		t.Fatalf("test-redirect = %d %s, want 200 reached", w.Code, w.Body.String())
	}
	fr.mu.Lock()
	spec := fr.lastSpec
	fr.mu.Unlock()
	pc := spec.ProxyConfig

	var rules []string
	for _, ig := range pc.Injection {
		rules = append(rules, ig.Rule.Host+" "+ig.Rule.Header+" "+ig.Rule.SecretName)
	}
	if !slices.Equal(rules, []string{"artifactory.corp Authorization npm-mirror-token"}) {
		t.Errorf("proxy injections = %q, want the row's token rule for artifactory.corp", rules)
	}
	if !slices.Equal(pc.MITMHosts, []string{"artifactory.corp:443"}) || pc.MITMCACertPEM == "" {
		t.Errorf("MITM hosts = %v (CA minted: %t), want artifactory.corp:443 with a per-run CA", pc.MITMHosts, pc.MITMCACertPEM != "")
	}
	if !slices.Contains(pc.Policy.AllowedDomains, "artifactory.corp:443") {
		t.Errorf("probe egress = %v, want the port-qualified mirror entry a run gets", pc.Policy.AllowedDomains)
	}
	for _, env := range []map[string]string{spec.Env, spec.SecretEnv} {
		for k, v := range env {
			if strings.Contains(v, tokenValue) {
				t.Errorf("sandbox env %s holds the mirror token", k)
			}
		}
	}
	if strings.Contains(w.Body.String(), tokenValue) {
		t.Error("the response body holds the mirror token")
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, ev := range ps.events {
		if strings.Contains(string(ev.Data), tokenValue) {
			t.Errorf("audit event %q holds the mirror token", ev.Action)
		}
	}
}

func TestHandleTestSiteConfigRedirect_Bypass(t *testing.T) {
	fr := &probeFakeRunner{exitCode: redirectProbeBypassCode}
	srv, _ := newProbeHarness(t, redirectSiteConfig(), fr)

	body := `{"from":"registry.npmjs.org","to":"artifactory.corp/npm"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "bypass" {
		t.Errorf("state = %q, want bypass (mirror reachable AND the public host still directly reachable); detail=%q", got.State, got.Detail)
	}
}

func TestHandleTestSiteConfigRedirect_BlockedWithRealError(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 35} // curl: TLS handshake failed
	srv, _ := newProbeHarness(t, redirectSiteConfig(), fr)

	body := `{"from":"registry.npmjs.org","to":"artifactory.corp/npm"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "blocked" {
		t.Errorf("state = %q, want blocked", got.State)
	}
	if !strings.Contains(got.Detail, "TLS handshake failed") {
		t.Errorf("detail = %q, want the real curl error", got.Detail)
	}
}

// TestHandleTestSiteConfigRedirect_UnknownFromIsRefused pins the SSRF guard:
// a `from` that does not name a row in the stored EgressRedirects must be
// refused (404) and must NEVER cause a probe sandbox to launch against
// whatever `to` the caller supplied -- that would be an SSRF gadget built on
// the operator's own throwaway-sandbox credentials.
func TestHandleTestSiteConfigRedirect_UnknownFromIsRefused(t *testing.T) {
	fr := &probeFakeRunner{}
	srv, ps := newProbeHarness(t, redirectSiteConfig(), fr)

	body := `{"from":"not-configured.example.com","to":"169.254.169.254"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if ps.runCount() != 0 {
		t.Fatal("SSRF guard violated: an unconfigured from must never launch a probe sandbox")
	}
}

func TestHandleTestSiteConfigRedirect_MissingFrom(t *testing.T) {
	fr := &probeFakeRunner{}
	srv, _ := newProbeHarness(t, redirectSiteConfig(), fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, `{"to":"artifactory.corp/npm"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 when from is omitted; body=%s", w.Code, w.Body.String())
	}
}

func TestHandleTestSiteConfigRedirect_NoRunner(t *testing.T) {
	srv, ps := newProbeHarness(t, redirectSiteConfig(), nil)
	body := `{"from":"registry.npmjs.org","to":"artifactory.corp/npm"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "no_runner" {
		t.Errorf("state = %q, want no_runner", got.State)
	}
	if ps.runCount() != 0 {
		t.Error("no_runner must never attempt to launch a sandbox")
	}
}

// timeout / cleanup

// TestSiteConfigProbe_TimeoutReclaimsSandbox pins the hard bound: a probe
// whose task never finishes must not hold a live sandbox forever. It shrinks
// the package's wait timeout so the test does not take the real 90s.
// probeFakeRunner's Exec always succeeds (a real run.exec success event
// lands in the audit trail before its Wait ever blocks), so this is the
// exec-succeeded shape and the correct state is `timed_out` (0.6.6) — see
// TestHandleTestSiteConfigProxy_TimeoutAfterExecIsTimedOut for the fuller
// assertion on that state's own detail; this test's job is only the
// reclaim invariant, which holds identically either way.
func TestSiteConfigProbe_TimeoutReclaimsSandbox(t *testing.T) {
	orig := siteConfigProbeWaitTimeout
	siteConfigProbeWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { siteConfigProbeWaitTimeout = orig })

	fr := &probeFakeRunner{block: true} // Wait never returns on its own
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, fr)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 even on a probe timeout (still a definite, if blocked, answer); body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "timed_out" {
		t.Errorf("state = %q, want timed_out (the fake runner's Exec succeeds before Wait blocks)", got.State)
	}

	if n := fr.stops(); n != 1 {
		t.Errorf("StopSandbox calls = %d, want exactly 1 (the hung probe's sandbox must be torn down)", n)
	}
	if st := ps.soleRunState(); st != types.RunKilled {
		t.Errorf("run state = %q, want KILLED (a hung probe must not be left RUNNING forever)", st)
	}
}

// TestHandleTestSiteConfigProxy_TimeoutAfterExecIsTimedOut: a probe run
// whose task started (run.exec succeeded) but whose wait budget expired
// before the run itself ever reported completion must report `timed_out`,
// never `blocked` — a `blocked` verdict claims a real network fact was
// observed, a false signal for a KILLED run with no run.complete event that
// is not a proxy problem at all. The detail must carry both the sandbox
// agent status at the
// deadline (probeFakeRunner's default AgentStatus: RunRunning) and the
// control-plane URL to check, and the sandbox must still be reclaimed.
func TestHandleTestSiteConfigProxy_TimeoutAfterExecIsTimedOut(t *testing.T) {
	orig := siteConfigProbeWaitTimeout
	siteConfigProbeWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { siteConfigProbeWaitTimeout = orig })

	fr := &probeFakeRunner{block: true} // Exec succeeds; Wait never returns on its own
	cfg := baseTestConfig(newHarness(t), newProbeStore(types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}))
	ps := cfg.Store.(*probeStore)
	cfg.Audit = ps
	cfg.Runner = fr
	cfg.ControlPlaneURL = testControlPlaneURL
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "timed_out" {
		t.Fatalf("state = %q, want timed_out (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "RUNNING") {
		t.Errorf("detail = %q, want it to name the sandbox agent status observed at the deadline", got.Detail)
	}
	if !strings.Contains(got.Detail, testControlPlaneURL) {
		t.Errorf("detail = %q, want it to name WARDYN_CONTROL_PLANE_URL's configured value", got.Detail)
	}

	if n := fr.stops(); n != 1 {
		t.Errorf("StopSandbox calls = %d, want exactly 1 (a timed-out probe's sandbox must still be reclaimed)", n)
	}
	if st := ps.soleRunState(); st != types.RunKilled {
		t.Errorf("run state = %q, want KILLED (a timed-out probe must not be left RUNNING forever)", st)
	}
}

// TestHandleTestSiteConfigRedirect_TimeoutAfterExecIsTimedOut is the
// redirect-endpoint variant of the proxy test above.
func TestHandleTestSiteConfigRedirect_TimeoutAfterExecIsTimedOut(t *testing.T) {
	orig := siteConfigProbeWaitTimeout
	siteConfigProbeWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { siteConfigProbeWaitTimeout = orig })

	fr := &probeFakeRunner{block: true}
	cfg := baseTestConfig(newHarness(t), newProbeStore(redirectSiteConfig()))
	ps := cfg.Store.(*probeStore)
	cfg.Audit = ps
	cfg.Runner = fr
	cfg.ControlPlaneURL = testControlPlaneURL
	srv := New(cfg)

	body := `{"from":"registry.npmjs.org","to":"artifactory.corp/npm"}`
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "timed_out" {
		t.Fatalf("state = %q, want timed_out (detail=%q)", got.State, got.Detail)
	}
	if !strings.Contains(got.Detail, "RUNNING") || !strings.Contains(got.Detail, testControlPlaneURL) {
		t.Errorf("detail = %q, want it to name the agent status and the control plane URL", got.Detail)
	}
	if st := ps.soleRunState(); st != types.RunKilled {
		t.Errorf("run state = %q, want KILLED (a timed-out probe must still be reclaimed)", st)
	}
}

// lost-recording warning

// probeRecordingStore is a minimal recording.Store fake for the
// probeRecordingWarning tests: OpenCast is scriptable (found / a scriptable
// error); SaveCast/SaveCastNamed are never exercised here.
type probeRecordingStore struct {
	openErr error // nil: OpenCast "finds" the cast; else returned verbatim
}

func (s *probeRecordingStore) SaveCast(context.Context, string, io.Reader) error { return nil }
func (s *probeRecordingStore) SaveCastNamed(context.Context, string, string, io.Reader) error {
	return nil
}
func (s *probeRecordingStore) OpenCast(context.Context, string) (io.ReadCloser, error) {
	if s.openErr != nil {
		return nil, s.openErr
	}
	return io.NopCloser(strings.NewReader("cast data")), nil
}
func (s *probeRecordingStore) StatAndTail(context.Context, string, int64) (int64, []byte, error) {
	if s.openErr != nil {
		return 0, nil, s.openErr
	}
	return int64(len("cast data")), []byte("cast data"), nil
}

// TestProbeRecordingWarning covers probeRecordingWarning's own decision table
// directly (not through a full probe run): a `reached` verdict whose own
// recording never reached the control plane (RecordingStore.OpenCast ->
// recording.ErrNotFound) must warn, even though egress itself worked --
// every other combination (recording present, no store configured, the
// runner doesn't advertise SessionRecording, or the verdict isn't `reached`
// in the first place) must not.
func TestProbeRecordingWarning(t *testing.T) {
	runID := uuid.New()
	cases := []struct {
		name    string
		state   string
		store   recording.Store
		sessRec bool
		want    bool
	}{
		{"reached + recording present: no warning", "reached", &probeRecordingStore{}, true, false},
		{"reached + recording missing: warning", "reached", &probeRecordingStore{openErr: recording.ErrNotFound}, true, true},
		{"reached + missing but no store configured: no warning", "reached", nil, true, false},
		{"reached + missing but runner doesn't advertise recording: no warning", "reached", &probeRecordingStore{openErr: recording.ErrNotFound}, false, false},
		{"blocked + missing: never checked, no warning", "blocked", &probeRecordingStore{openErr: recording.ErrNotFound}, true, false},
		{"reached + some other OpenCast error: no warning (not ErrNotFound)", "reached", &probeRecordingStore{openErr: errors.New("disk full")}, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := baseTestConfig(newHarness(t), newProbeStore(types.SiteConfig{}))
			cfg.RecordingStore = c.store
			cfg.Runner = &probeFakeRunner{sessionRecording: c.sessRec}
			cfg.ControlPlaneURL = testControlPlaneURL
			srv := New(cfg)

			got := srv.probeRecordingWarning(context.Background(), c.state, runID)
			if (got != "") != c.want {
				t.Fatalf("warning = %q, want non-empty=%v", got, c.want)
			}
			if c.want && !strings.Contains(got, testControlPlaneURL) {
				t.Errorf("warning = %q, want it to name the control plane URL to check", got)
			}
		})
	}
}

// TestHandleTestSiteConfigProxy_ReachedWithLostRecordingWarns end-to-ends the
// warning through the real handler: a healthy proxy probe whose own
// recording never reached the control plane must still report state=reached
// (egress genuinely works) but carry a non-empty Warning.
func TestHandleTestSiteConfigProxy_ReachedWithLostRecordingWarns(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0, sessionRecording: true}
	cfg := baseTestConfig(newHarness(t), newProbeStore(types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}))
	ps := cfg.Store.(*probeStore)
	cfg.Audit = ps
	cfg.Runner = fr
	cfg.RecordingStore = &probeRecordingStore{openErr: recording.ErrNotFound}
	cfg.ControlPlaneURL = testControlPlaneURL
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := decodeProbeResponse(t, w.Body.String())
	if got.State != "reached" {
		t.Fatalf("state = %q, want reached (egress itself worked)", got.State)
	}
	if got.Warning == "" {
		t.Fatal("warning = \"\", want a non-empty lost-recording warning")
	}
	if !strings.Contains(got.Warning, testControlPlaneURL) {
		t.Errorf("warning = %q, want it to name the control plane URL", got.Warning)
	}
}

// TestHandleTestSiteConfigProxy_ReachedWithRecordingPresentNoWarning is the
// flip side: a probe whose own recording DID land must carry no warning at
// all (the JSON field must be omitted, not merely empty-string-rendered --
// omitempty on Warning covers that).
func TestHandleTestSiteConfigProxy_ReachedWithRecordingPresentNoWarning(t *testing.T) {
	fr := &probeFakeRunner{exitCode: 0, sessionRecording: true}
	cfg := baseTestConfig(newHarness(t), newProbeStore(types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}))
	cfg.Audit = cfg.Store.(*probeStore)
	cfg.Runner = fr
	cfg.RecordingStore = &probeRecordingStore{}
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"warning"`) {
		t.Errorf("body = %s, want no warning field when the recording landed", w.Body.String())
	}
}

// operator-only

// TestHandleTestSiteConfig_OperatorOnly reuses rbac_test.go's SSO-session
// harness (rbacServer/ssoSession/doSSO, same package) to prove both new
// routes sit behind requireOperator: a signed-in human outside the operator
// allowlist must be refused, never reach the handler.
func TestHandleTestSiteConfig_OperatorOnly(t *testing.T) {
	srv := rbacServer(t, rbacOperator)
	viewer := ssoSession(t, "sub-viewer", rbacViewer, oidc.RoleUser)
	for _, path := range []string{
		"/api/v1/site-config/test-proxy",
		"/api/v1/site-config/test-redirect",
	} {
		t.Run(path, func(t *testing.T) {
			w := doSSO(t, srv, http.MethodPost, path, viewer, "{}")
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (viewer must not reach this handler): %s", w.Code, w.Body.String())
			}
		})
	}
}

// mustQuote JSON-quotes a string for inline test bodies.
func mustQuote(v string) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestProbeFailureDetail_RunCompleteFailureWinsOverEarlierLaunchFailure: the
// audit trail is in seq order and some launch-phase failures are NON-fatal
// (a lost sandbox ref, a grant that could not be written) — the run still
// executes. A later run.complete failure proves the task ran, so it must win
// over the earlier event: this is a `blocked`-class result, never `not_run`.
func TestProbeFailureDetail_RunCompleteFailureWinsOverEarlierLaunchFailure(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.create", Outcome: "failure",
			Data: mustJSON(map[string]any{"sandbox_ref": "sb-1", "set_sandbox_ref_error": "store: connection reset"})},
		{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{"error": "wait: broken pipe"})},
	}
	srv := New(baseTestConfig(newHarness(t), ps))

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if res.neverRan {
		t.Fatal("neverRan = true, want false: a run.complete failure after a non-fatal launch failure means the sandbox DID run")
	}
	if !strings.Contains(res.incompleteReason, "run.complete: wait: broken pipe") {
		t.Errorf("incompleteReason = %q, want the run.complete event's error, not the earlier non-fatal one", res.incompleteReason)
	}
}

// TestProbeFailureDetail_WaitsForALateRunCompleteEvent: the completion
// watcher CASes the run to FAILED before finalizeRunTail records
// run.complete, so a probe poll can see the terminal state while the trail is
// still empty. probeFailureDetail must re-read briefly instead of reporting
// "failed for an unreported reason" (which classifies as blocked -- the
// verdict this release removes for a task that never ran).
func TestProbeFailureDetail_WaitsForALateRunCompleteEvent(t *testing.T) {
	oldTries, oldInterval := probeTrailSettleTries, probeTrailSettleInterval
	probeTrailSettleTries, probeTrailSettleInterval = 20, 10*time.Millisecond
	t.Cleanup(func() { probeTrailSettleTries, probeTrailSettleInterval = oldTries, oldInterval })

	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	srv := New(baseTestConfig(newHarness(t), ps))
	go func() {
		time.Sleep(30 * time.Millisecond)
		ps.mu.Lock()
		ps.events = append(ps.events, types.AuditEvent{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{"exec_started": false, "error": "k8s: exec wait: agent container never started (CreateContainerConfigError: secret missing)"})})
		ps.mu.Unlock()
	}()

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if !res.neverRan {
		t.Fatalf("neverRan = false (reason %q), want true: the late run.complete event carries exec_started:false", res.incompleteReason)
	}
	if !strings.Contains(res.incompleteReason, "never started") {
		t.Errorf("incompleteReason = %q, want the driver's reason", res.incompleteReason)
	}
}

// TestProbeFailureDetail_LaunchFailureRowKeepsTheLaunchReason: a launch failure now also writes a run.complete row
// that says exec_started:false and carries no reason (failedRunEffects). It is not the run.complete that decides the
// verdict: the first failed launch event, worded with the run's hint, still names the cause.
func TestProbeFailureDetail_LaunchFailureRowKeepsTheLaunchReason(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{
		{RunID: &runID, Action: "run.create", Outcome: "failure", Data: mustJSON(map[string]any{"error": "docker: pull: not found"})},
		{RunID: &runID, Action: "run.complete", Outcome: "failure", Data: mustJSON(map[string]any{"exec_started": false, "state": "FAILED"})},
	}
	ps.runs[runID] = types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: "the sandbox could not be created: docker: pull: not found"}
	srv := New(baseTestConfig(newHarness(t), ps))

	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if !res.neverRan {
		t.Fatal("neverRan = false, want true: the run failed at launch")
	}
	if want := "run.create: the sandbox could not be created: docker: pull: not found"; res.incompleteReason != want {
		t.Errorf("incompleteReason = %q, want %q (the launch event with the run's hint, not the bare run.complete row)", res.incompleteReason, want)
	}
}

// TestProbeFailureDetail_DoesNotWaitOnALaunchFailure: a run whose row
// carries a FailureHint died at launch and will never get a run.complete --
// no re-read delay.
func TestProbeFailureDetail_DoesNotWaitOnALaunchFailure(t *testing.T) {
	oldTries, oldInterval := probeTrailSettleTries, probeTrailSettleInterval
	probeTrailSettleTries, probeTrailSettleInterval = 5, 200*time.Millisecond
	t.Cleanup(func() { probeTrailSettleTries, probeTrailSettleInterval = oldTries, oldInterval })

	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{{RunID: &runID, Action: "run.create", Outcome: "failure",
		Data: mustJSON(map[string]any{"error": "docker: pull: not found"})}}
	ps.runs[runID] = types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: "the sandbox could not be created: docker: pull: not found"}
	srv := New(baseTestConfig(newHarness(t), ps))
	start := time.Now()
	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if !res.neverRan {
		t.Fatal("neverRan = false, want true")
	}
	if time.Since(start) > 150*time.Millisecond {
		t.Errorf("probeFailureDetail waited %s on a trail that already explained the failure", time.Since(start))
	}
}

// TestProbeFailureDetail_ALaunchFailureNamesTheRunsOwnHint: a launch failure's audit row names only the failed
// step, so the verdict reads the run's failure hint, the cause the run page shows.
func TestProbeFailureDetail_ALaunchFailureNamesTheRunsOwnHint(t *testing.T) {
	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{{RunID: &runID, Action: "run.create", Outcome: "failure",
		Data: mustJSON(map[string]any{"error": auditStepCreateSandbox})}}
	hint := "the sandbox could not be created: image not found"
	ps.runs[runID] = types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: hint}
	srv := New(baseTestConfig(newHarness(t), ps))
	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if want := "run.create: " + hint; !res.neverRan || res.incompleteReason != want {
		t.Errorf("neverRan = %v, reason %q, want true and %q", res.neverRan, res.incompleteReason, want)
	}
}

// TestProbeFailureDetail_NonFatalEarlyFailureDoesNotShortCircuitTheWait: a
// NON-fatal failure event ahead of a late run.complete (a lost sandbox ref, a
// proxy resolve) must not be mistaken for the explanation -- the row has no
// FailureHint, so the re-read waits for run.complete and reads ITS exit code.
func TestProbeFailureDetail_NonFatalEarlyFailureDoesNotShortCircuitTheWait(t *testing.T) {
	oldTries, oldInterval := probeTrailSettleTries, probeTrailSettleInterval
	probeTrailSettleTries, probeTrailSettleInterval = 20, 10*time.Millisecond
	t.Cleanup(func() { probeTrailSettleTries, probeTrailSettleInterval = oldTries, oldInterval })

	runID := uuid.New()
	ps := newProbeStore(types.SiteConfig{})
	ps.events = []types.AuditEvent{{RunID: &runID, Action: "run.create", Outcome: "failure",
		Data: mustJSON(map[string]any{"sandbox_ref": "sb-1", "set_sandbox_ref_error": "store: connection reset"})}}
	ps.runs[runID] = types.AgentRun{ID: runID, State: types.RunFailed}
	srv := New(baseTestConfig(newHarness(t), ps))
	go func() {
		time.Sleep(30 * time.Millisecond)
		ps.mu.Lock()
		ps.events = append(ps.events, types.AuditEvent{RunID: &runID, Action: "run.complete", Outcome: "failure",
			Data: mustJSON(map[string]any{"exit_code": 7, "state": "FAILED"})})
		ps.mu.Unlock()
	}()
	res := srv.probeFailureDetail(context.Background(), runID, 0)
	if res.neverRan || !res.hasExitCode || res.exitCode != 7 {
		t.Fatalf("got neverRan=%v hasExitCode=%v exitCode=%d (%q), want the late run.complete's exit 7", res.neverRan, res.hasExitCode, res.exitCode, res.incompleteReason)
	}
}

// TestCurlFailureDetail_ProxyConnectRefusalIsNotANetworkFault: curl exits 56 when
// wardyn-proxy answers the CONNECT of an HTTPS target with a 403, so the verdict
// must name the proxy's refusal, and exit 22 must not claim to be that deny.
func TestCurlFailureDetail_ProxyConnectRefusalIsNotANetworkFault(t *testing.T) {
	if got := curlFailureDetail(56); !strings.Contains(got, "refused the HTTPS tunnel") || !strings.Contains(got, "internal_hosts") {
		t.Errorf("curlFailureDetail(56) = %q, want the proxy CONNECT refusal named", got)
	}
	if got := curlFailureDetail(22); strings.Contains(got, "looks like") || !strings.Contains(got, "plain-http") {
		t.Errorf("curlFailureDetail(22) = %q, want the plain-http-only wording", got)
	}
}
