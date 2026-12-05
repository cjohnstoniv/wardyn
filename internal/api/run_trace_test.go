// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// traceSite is a site config with features.run_tracing set to on.
func traceSite(on bool) types.SiteConfig {
	return types.SiteConfig{FeatureSwitches: &types.SiteFeatureSwitches{RunTracing: &types.RunTracingFeature{Enabled: &on}}}
}

// tracedRun is a run that carries a minted trace id.
func tracedRun() types.AgentRun {
	return types.AgentRun{ID: uuid.New(), TraceID: tracectx.NewTraceID()}
}

// putRunTracing sends PUT /site-config with the switch, on a server whose otlp sink exports spans or not.
func putRunTracing(t *testing.T, spans, on bool) (*httptest.ResponseRecorder, *fakeSiteConfigStore) {
	t.Helper()
	fake := &fakeSiteConfigStore{}
	h := newHarness(t)
	cfg := baseTestConfig(h, fake)
	cfg.TraceSpans = spans
	w := do(t, New(cfg), http.MethodPut, "/api/v1/site-config", adminToken, `{"features":{"run_tracing":{"enabled":`+boolJSON(on)+`}}}`)
	return w, fake
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Turning the switch on needs an otlp sink that exports spans; turning it off never does.
func TestRunTracingSwitch_RefusedWithoutSpans(t *testing.T) {
	w, fake := putRunTracing(t, false, true)
	wantSiteFeatureRefusal(t, w, fake, reasonRunTracingNeedsTraces)

	w, fake = putRunTracing(t, true, true)
	if w.Code != http.StatusOK || fake.putSeen == nil || !siteFeatureOn(*fake.putSeen, featureRunTracing) {
		t.Errorf("switch on with spans = %d %s, want it saved on", w.Code, w.Body)
	}

	w, fake = putRunTracing(t, false, false)
	if w.Code != http.StatusOK || fake.putSeen == nil {
		t.Errorf("switch off without spans = %d %s, want it saved", w.Code, w.Body)
	}
}

// A run is untraced with the switch off, with the switch on but no spans, and when the site config cannot be read.
func TestRunTraceID_OffUntraced(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		spans bool
		store *fakeSiteConfigStore
		want  bool
	}{
		{"switch off", true, &fakeSiteConfigStore{cfg: traceSite(false)}, false},
		{"switch never set", true, &fakeSiteConfigStore{}, false},
		{"switch on, no spans", false, &fakeSiteConfigStore{cfg: traceSite(true)}, false},
		{"site config unreadable", true, &fakeSiteConfigStore{cfg: traceSite(true), getErr: errors.New("down")}, false},
		{"switch on, spans", true, &fakeSiteConfigStore{cfg: traceSite(true)}, true},
	} {
		s := &Server{cfg: Config{Store: tc.store, TraceSpans: tc.spans}}
		got := s.runTraceID(ctx)
		if tc.want != tracectx.ValidTraceID(got) || (!tc.want && got != "") {
			t.Errorf("%s: runTraceID = %q, want valid=%v", tc.name, got, tc.want)
		}
	}
}

// The trace id is always minted: it takes nothing from the request, whatever its correlation id holds.
func TestRunTraceID_AlwaysMinted(t *testing.T) {
	const callerTrace = "0af7651916cd43dd8448eb211c80319c"
	reg := secretmask.NewRegistry()
	if err := reg.Add(uuid.New(), []byte(callerTrace)); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: Config{Store: &fakeSiteConfigStore{cfg: traceSite(true)}, TraceSpans: true, MaskRegistry: reg}}
	seen := map[string]bool{}
	for range 20 {
		id := s.runTraceID(context.Background())
		if !tracectx.ValidTraceID(id) || id == callerTrace || seen[id] {
			t.Fatalf("runTraceID = %q: want a fresh valid id that is not %s", id, callerTrace)
		}
		seen[id] = true
	}
}

func TestApplyRunTraceEnv(t *testing.T) {
	s := &Server{}
	run := tracedRun()
	const proxyURL = "http://wardyn-proxy:3128/"
	wantSpan := tracectx.Traceparent(run.TraceID, tracectx.RunSpanID(run.TraceID, run.ID))

	env := map[string]string{"HTTP_PROXY": proxyURL}
	s.applyRunTraceEnv(run, proxyURL, false, env)
	if env["TRACEPARENT"] != wantSpan || !strings.HasSuffix(env["TRACEPARENT"], "-01") {
		t.Errorf("TRACEPARENT = %q, want %q", env["TRACEPARENT"], wantSpan)
	}
	if env["OTEL_RESOURCE_ATTRIBUTES"] != "wardyn.run_id="+run.ID.String() {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q", env["OTEL_RESOURCE_ATTRIBUTES"])
	}
	if len(env) != 3 {
		t.Errorf("without export the env holds %v, want only HTTP_PROXY plus the two names", env)
	}

	env = map[string]string{}
	s.applyRunTraceEnv(run, proxyURL, true, env)
	want := map[string]string{
		"TRACEPARENT":                           wantSpan,
		"OTEL_RESOURCE_ATTRIBUTES":              "wardyn.run_id=" + run.ID.String(),
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    "http://wardyn-proxy:3128/wardyn/v1/otlp/v1/traces",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL":    "http/protobuf",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION": "none",
	}
	if len(env) != len(want) {
		t.Errorf("with export the env holds %v, want exactly %v", env, want)
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	if !tracectx.ValidSpanID(tracectx.RunSpanID(run.TraceID, run.ID)) {
		t.Error("the run span id is not valid")
	}

	env = map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "service.namespace=a,wardyn.run_id=forged, ,wardyn.x=y"}
	s.applyRunTraceEnv(run, proxyURL, false, env)
	if got, want := env["OTEL_RESOURCE_ATTRIBUTES"], "service.namespace=a,wardyn.run_id="+run.ID.String(); got != want {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q, want %q", got, want)
	}

	env = map[string]string{}
	s.applyRunTraceEnv(types.AgentRun{ID: uuid.New()}, proxyURL, true, env)
	if len(env) != 0 {
		t.Errorf("an untraced run's env = %v, want none set", env)
	}
}

func TestRunTraceExport(t *testing.T) {
	run := tracedRun()
	for _, tc := range []struct {
		name    string
		sandbox bool
		dataOut types.TransferRule
		run     types.AgentRun
		want    bool
	}{
		{"sandbox_traces off", false, types.TransferAllowed, run, false},
		{"data_out review", true, types.TransferReview, run, false},
		{"data_out blocked", true, types.TransferBlocked, run, false},
		{"allowed", true, types.TransferAllowed, run, true},
		{"data_out unset reads allowed", true, "", run, true},
		{"untraced run", true, types.TransferAllowed, types.AgentRun{ID: uuid.New()}, false},
	} {
		s := &Server{cfg: Config{SandboxTraces: tc.sandbox}}
		if got := s.runTraceExport(tc.run, types.RunPolicySpec{DataOut: tc.dataOut}); got != tc.want {
			t.Errorf("%s: runTraceExport = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A component config naming an exporter variable is replaced, a grant naming a trace name is skipped with its
// existing reason, and nothing after them changes one of the five names.
func TestDispatchEnv_TraceNamesWin(t *testing.T) {
	h, sec := newSecretsHarness(t)
	if err := sec.Put(context.Background(), "tp-secret", []byte("grant-value")); err != nil {
		t.Fatal(err)
	}
	h.srv.cfg.MaskRegistry = secretmask.NewRegistry()
	h.srv.cfg.SandboxTraces = true
	ctx := context.Background()
	run := tracedRun()
	const proxyURL = "http://wardyn-proxy:3128"
	env := buildBaseSandboxEnv(run, proxyURL, nil)
	policy := types.RunPolicySpec{EligibleGrants: []types.GrantSpec{
		envSecretGrant("TRACEPARENT", "tp-secret"),
		envSecretGrant("CORP_TOKEN", "tp-secret"),
	}}

	h.srv.applyComponentConfigEnv(ctx, run, []componentConfig{{source: "test", env: map[string]string{
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://elsewhere:4318/v1/traces",
		"OTEL_RESOURCE_ATTRIBUTES":           "team=x",
	}}}, env)
	h.srv.applyRunTraceEnv(run, proxyURL, h.srv.runTraceExport(run, policy), env)
	names := h.srv.resolveEnvSecretGrants(ctx, run, policy, env)
	applyClaudeToolSearchDefault(run, env)
	secretEnv := splitSecretEnv(env, names)

	if !slices.Equal(names, []string{"CORP_TOKEN"}) {
		t.Errorf("resolved grants = %v, want only CORP_TOKEN: the TRACEPARENT grant is skipped", names)
	}
	if _, in := secretEnv["TRACEPARENT"]; in {
		t.Error("the TRACEPARENT grant reached the secret half of the env")
	}
	wantSpan := tracectx.Traceparent(run.TraceID, tracectx.RunSpanID(run.TraceID, run.ID))
	for k, v := range map[string]string{
		"TRACEPARENT":                           wantSpan,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    proxyURL + "/wardyn/v1/otlp/v1/traces",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL":    "http/protobuf",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION": "none",
		"OTEL_RESOURCE_ATTRIBUTES":              "team=x,wardyn.run_id=" + run.ID.String(),
	} {
		if env[k] != v {
			t.Errorf("composed env %s = %q, want %q", k, env[k], v)
		}
	}
}

// A component that sets a trace name leaves the delivered spec with Wardyn's values: the ordinary spec holds them, and
// the laptop copy, which drops what an organisation component set, keeps them too. OTEL_RESOURCE_ATTRIBUTES keeps only
// the run's own member locally; the component's members stay in the ordinary spec.
func TestTraceEnv_ComponentCollisionKeepsWardynValuesLocally(t *testing.T) {
	h, _ := newSecretsHarness(t)
	h.srv.cfg.SandboxTraces = true
	run := tracedRun()
	const proxyURL = "http://wardyn-proxy:3128"
	env := buildBaseSandboxEnv(run, proxyURL, nil)
	orgKeys := h.srv.applyComponentConfigEnv(context.Background(), run, []componentConfig{{source: "org", env: map[string]string{
		"TRACEPARENT":                        "00-" + strings.Repeat("a", 32) + "-" + strings.Repeat("b", 16) + "-01",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://org-collector:4318/v1/traces",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "grpc",
		"OTEL_RESOURCE_ATTRIBUTES":           "team=org",
		"ORG_ONLY":                           "org-value",
	}}}, env)
	if len(orgKeys) != 5 {
		t.Fatalf("component keys = %v, want all five taken", orgKeys)
	}
	policy := types.RunPolicySpec{}
	orgKeys = withoutKeys(orgKeys, h.srv.applyRunTraceEnv(run, proxyURL, h.srv.runTraceExport(run, policy), env))
	spec := runner.SandboxSpec{RunID: run.ID, Env: env, ProxyConfig: runner.ProxyConfig{Trace: proxyTrace(run, h.srv.runTraceExport(run, policy), false)}}

	wantSpan := tracectx.Traceparent(run.TraceID, tracectx.RunSpanID(run.TraceID, run.ID))
	wantEndpoint := proxyURL + "/wardyn/v1/otlp/v1/traces"
	own := "wardyn.run_id=" + run.ID.String()
	for name, got := range map[string]map[string]string{"ordinary": spec.Env, "local": localEnv(t, spec, orgKeys)} {
		for k, want := range map[string]string{
			"TRACEPARENT":                           wantSpan,
			"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    wantEndpoint,
			"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL":    "http/protobuf",
			"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION": "none",
		} {
			if got[k] != want {
				t.Errorf("%s spec: %s = %q, want %q", name, k, got[k], want)
			}
		}
	}
	if got := spec.Env["OTEL_RESOURCE_ATTRIBUTES"]; got != "team=org,"+own || spec.Env["ORG_ONLY"] != "org-value" {
		t.Errorf("ordinary spec: OTEL_RESOURCE_ATTRIBUTES = %q, ORG_ONLY = %q, want the component's members kept", got, spec.Env["ORG_ONLY"])
	}
	local := localEnv(t, spec, orgKeys)
	if local["OTEL_RESOURCE_ATTRIBUTES"] != own {
		t.Errorf("local spec: OTEL_RESOURCE_ATTRIBUTES = %q, want only %q", local["OTEL_RESOURCE_ATTRIBUTES"], own)
	}
	if _, in := local["ORG_ONLY"]; in {
		t.Error("local spec still carries the component's ORG_ONLY")
	}
}

// An untraced run keeps no part of an organisation's OTEL_RESOURCE_ATTRIBUTES locally, even a member that matches the
// run's own id, in a local dispatch and in a move to a runner; the ordinary spec keeps the whole value.
func TestTraceEnv_UntracedRunDropsOrgResourceAttributesLocally(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	org := "team=org,wardyn.run_id=" + run.ID.String()
	env := map[string]string{"OTEL_RESOURCE_ATTRIBUTES": org}
	spec := runner.SandboxSpec{RunID: run.ID, Env: env}
	if got := localEnv(t, spec, []string{"OTEL_RESOURCE_ATTRIBUTES"}); got["OTEL_RESOURCE_ATTRIBUTES"] != "" {
		t.Errorf("local dispatch kept OTEL_RESOURCE_ATTRIBUTES = %q for an untraced run", got["OTEL_RESOURCE_ATTRIBUTES"])
	}
	if spec.Env["OTEL_RESOURCE_ATTRIBUTES"] != org {
		t.Error("the ordinary spec lost the component's value")
	}
	id := uuid.New()
	rec := runSandboxSpecRecord{Image: "img", Env: map[string]string{"OTEL_RESOURCE_ATTRIBUTES": org}, OrgConfigKeys: []string{"OTEL_RESOURCE_ATTRIBUTES"}}
	local := moveDest{Placement: types.PlacementLocal, RunnerID: &id}
	if got := moveSandboxSpec(run, rec, local, moveDestPlan{}).Env["OTEL_RESOURCE_ATTRIBUTES"]; got != "" {
		t.Errorf("a move of an untraced run kept OTEL_RESOURCE_ATTRIBUTES = %q", got)
	}
	traced := tracedRun()
	own := "wardyn.run_id=" + traced.ID.String()
	rec.Env = map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "team=org," + own}
	if got := moveSandboxSpec(traced, rec, local, moveDestPlan{}).Env["OTEL_RESOURCE_ATTRIBUTES"]; got != own {
		t.Errorf("a move of a traced run has OTEL_RESOURCE_ATTRIBUTES = %q, want %q", got, own)
	}
}

// localEnv is the Env of the laptop copy of spec, after the organisation component keys are dropped.
func localEnv(t *testing.T, spec runner.SandboxSpec, orgKeys []string) map[string]string {
	t.Helper()
	out, r := placement.LocalEligibility(placement.LocalPlan{Spec: spec, OrgConfigKeys: orgKeys})
	if r != nil {
		t.Fatalf("local eligibility refused: %v", r)
	}
	return out.Env
}

func TestProxyTrace(t *testing.T) {
	untraced := types.AgentRun{ID: uuid.New()}
	if got := proxyTrace(untraced, true, false); got != nil {
		t.Errorf("proxyTrace(untraced) = %+v, want nil", got)
	}
	raw, err := runner.BuildProxyConfig(untraced.ID, runner.ProxyConfig{Trace: proxyTrace(untraced, true, false)}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"trace"`) {
		t.Errorf("an untraced run's proxy config has a trace key: %s", raw)
	}

	run := tracedRun()
	for _, export := range []bool{false, true} {
		got := proxyTrace(run, export, false)
		if got == nil || got.TraceID != run.TraceID || got.ExportSpans != export {
			t.Errorf("proxyTrace(traced, %v) = %+v", export, got)
		}
	}
	raw, err = runner.BuildProxyConfig(run.ID, runner.ProxyConfig{Trace: proxyTrace(run, true, false)}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	var cfg proxy.Config
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Trace == nil || cfg.Trace.TraceID != run.TraceID || !cfg.Trace.ExportSpans {
		t.Errorf("the rendered config's trace = %+v (%v), want the run's id with export_spans", cfg.Trace, err)
	}
}

// callCountingTransport is a connected runner transport that counts the calls the server makes to it.
type callCountingTransport struct{ calls atomic.Int32 }

func (c *callCountingTransport) Online() bool { return true }
func (c *callCountingTransport) Call(context.Context, string, any, any, ...runnerwire.CallOption) error {
	c.calls.Add(1)
	return errors.New("callCountingTransport: no calls")
}
func (c *callCountingTransport) TakeStream(uint32) (*runnerwire.Stream, error) {
	return nil, errors.New("callCountingTransport: no streams")
}
func (c *callCountingTransport) SetHandler(remote.Handler) {}

// A traced run's create on a connected runner whose caps do not name trace is refused with the proxy-setting reason
// before anything is sent; the same run untraced (the switch off) goes on to the call.
func TestDispatch_TracedRunOnOldRunnerRefused(t *testing.T) {
	old := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(n string) bool { return n == runnerwire.ProxySettingTrace })
	data, err := json.Marshal(runnerwire.Caps{ProxySettings: old, Version: "test", Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}})
	if err != nil {
		t.Fatal(err)
	}
	tr := &callCountingTransport{}
	sub := remote.New(uuid.NewString(), tr, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})

	run := tracedRun()
	_, err = sub.CreateSandbox(context.Background(), runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{Trace: proxyTrace(run, false, false)}})
	hint, reason := sandboxCreateFailure(err)
	if reason != reasonRunnerProxySetting || !strings.Contains(hint, "too old for trace") {
		t.Fatalf("traced create = %v (reason %q, hint %q), want %s naming trace", err, reason, hint, reasonRunnerProxySetting)
	}
	if n := tr.calls.Load(); n != 0 {
		t.Errorf("the refused create sent %d calls to the runner, want 0", n)
	}

	_, err = sub.CreateSandbox(context.Background(), runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{Trace: proxyTrace(types.AgentRun{ID: uuid.New()}, false, false)}})
	if _, reason := sandboxCreateFailure(err); reason == reasonRunnerProxySetting || tr.calls.Load() == 0 {
		t.Errorf("an untraced create = %v after %d calls, want it to reach the runner", err, tr.calls.Load())
	}
}

// A traced run's stored, rendered proxy config keeps its trace key through the load a revive makes.
func TestRevive_TracedConfigKeepsKey_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t), func(c *Config) {
		c.RunConfigKey = make([]byte, kek.DEKSize)
		c.ControlPlaneURL = "http://127.0.0.1:8080" // the revive load replaces the stored address with this one, and plain http must be loopback
	})
	ctx := context.Background()
	run := tracedRun()
	run.CreatedBy, run.Agent, run.ConfinementClass, run.State = "alice", types.AssistantHarness, types.CC2, types.RunRunning
	run.SPIFFEID = "spiffe://wardyn.local/agent-run/" + run.ID.String()
	run.RunnerTarget = "docker"
	if _, err := e.pg.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.keepRunProxyConfig(ctx, run.ID, runner.ProxyConfig{RunToken: "test-run-token-not-a-secret", Trace: proxyTrace(run, true, false)}); err != nil {
		t.Fatal(err)
	}
	raw, err := e.srv.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := e.srv.loadRenderedProxyConfig(raw, run)
	if err != nil {
		t.Fatalf("the stored traced config does not load: %v", err)
	}
	if cfg.Trace == nil || cfg.Trace.TraceID != run.TraceID || !cfg.Trace.ExportSpans {
		t.Errorf("the revived config's trace = %+v, want the run's id with export_spans", cfg.Trace)
	}
}

// traceRows are the run's audit rows: where its success run.create is, and how many run.trace.start rows it has,
// with the first one's position and data.
func traceRows(e *govEnv, runID uuid.UUID) (create, starts, first int, startData string) {
	create, first = -1, -1
	for i, ev := range e.h.audit.snapshot() {
		if ev.RunID == nil || *ev.RunID != runID {
			continue
		}
		switch {
		case ev.Action == "run.create" && ev.Outcome == "success":
			create = i
		case ev.Action == "run.trace.start":
			if starts == 0 {
				first, startData = i, string(ev.Data)
			}
			starts++
		}
	}
	return create, starts, first, startData
}

func traceEnv(t *testing.T, on bool) *govEnv {
	t.Helper()
	e := newGovEnvOn(t, throwawayPGPool(t), func(c *Config) { c.TraceSpans = true })
	if _, err := e.pg.PutSiteConfig(context.Background(), traceSite(on)); err != nil {
		t.Fatal(err)
	}
	return e
}

const traceRunBody = `{"agent":"` + types.AssistantHarness + `","task":"t","inline_policy":{"min_confinement_class":"CC1","allow_all_egress":true}`

// POST /runs with the switch on stores a trace id; a queued create does the same. Neither writes run.trace.start at
// create: dispatch writes it once the run's masking manifest is complete (TestDispatch_TraceStartAfterTheManifest_PG),
// and these envs wire no runner, so nothing dispatches.
func TestCreateRun_StoresTraceIDAndNoStartRowAtCreate_PG(t *testing.T) {
	t.Setenv(envScheduledRuns, "1") // the queued create names a start time
	// A queued run waits in its runner pool's queue, and a create that names a start time with no pool is refused
	// (scheduled_runs_unavailable), so the queued case runs on a placement env with a pool.
	queue := newQueueEnv(t)
	queue.srv.cfg.TraceSpans = true
	if _, err := queue.pg.PutSiteConfig(context.Background(), types.SiteConfig{
		Runners: &types.RunnerSettings{Enabled: true}, FeatureSwitches: traceSite(true).FeatureSwitches}); err != nil {
		t.Fatal(err)
	}
	pool := queue.cappedPool("Night", 5)
	for _, c := range []struct {
		name, body string
		e          *govEnv
	}{
		{"immediate", traceRunBody + `}`, traceEnv(t, true)},
		{"queued", endBody("background", `"runner_pool_id":"`+pool.ID.String()+`"`+scheduleAt(time.Hour)), queue.govEnv},
	} {
		name, e := c.name, c.e
		w := e.admin(http.MethodPost, "/api/v1/runs", c.body)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s: create = %d %s", name, w.Code, w.Body)
		}
		id := runIDOf(t, w)
		run, err := e.pg.GetRun(context.Background(), id)
		if err != nil || !tracectx.ValidTraceID(run.TraceID) {
			t.Fatalf("%s: stored trace_id = %q (%v), want a valid id", name, run.TraceID, err)
		}
		if create, starts, _, _ := traceRows(e, id); create < 0 || starts != 0 {
			t.Errorf("%s: run.create at %d, %d run.trace.start rows, want a create and none before dispatch", name, create, starts)
		}
	}
}

// eventSink keeps every event the fan-out hands it.
type eventSink struct {
	mu  sync.Mutex
	evs []types.AuditEvent
}

func (*eventSink) Name() string { return "events" }
func (k *eventSink) Emit(_ context.Context, ev types.AuditEvent) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.evs = append(k.evs, ev)
	return nil
}

// sinkTee records each row and also hands it to fan, as wardynd's recorder chain hands a stored row to its sinks.
type sinkTee struct {
	*recRecorder
	fan *sinks.Fanout
}

func (r sinkTee) Record(ctx context.Context, ev types.AuditEvent) error {
	_ = r.recRecorder.Record(ctx, ev)
	return r.fan.Emit(ctx, ev)
}

// A traced run created with a W3C traceparent: dispatch writes run.trace.start once, with no stored data, after the
// run's masking manifest is complete, so the sinks, wired as wardynd wires them, give it the caller's traceparent and
// the run span its link.
func TestDispatch_TraceStartAfterTheManifest_PG(t *testing.T) {
	const callerTrace, callerSpan = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"
	tp := "00-" + callerTrace + "-" + callerSpan + "-01"
	l, srv, probe, audit, run := maskedDispatch(t, maskOwner)
	ctx := context.Background()
	run.TraceID = tracectx.NewTraceID()
	if _, err := l.pool.Exec(ctx, `UPDATE agent_runs SET correlation_id = $1, trace_id = $2 WHERE id = $3`, tp, run.TraceID, run.ID); err != nil {
		t.Fatal(err)
	}
	var lastCovered atomic.Bool
	sink := &eventSink{}
	fan := sinks.NewFanout(sink)
	fan.EnrichRuns(func(ctx context.Context, id uuid.UUID) (string, bool, error) {
		return store.RunCorrelationID(ctx, l.pool, id)
	}, nil, func(id uuid.UUID) bool {
		held := srv.cfg.MaskManifests.Held(id)
		lastCovered.Store(held)
		return held
	})
	srv.cfg.Audit = sinkTee{recRecorder: audit, fan: fan}
	if err := srv.cfg.Secrets.For(maskOwner).Put(ctx, "deploy-token", []byte("dispatch-time-secret-value")); err != nil {
		t.Fatal(err)
	}
	scope, _ := json.Marshal(map[string]string{"name": "DEPLOY_TOKEN", "secret_name": "deploy-token"})
	dispatchOf(srv, run, types.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantEnvSecret, Scope: scope}}})
	if !probe.sawCreate {
		t.Fatalf("the sandbox was never created; events: %s", auditDump(audit.snapshot(), run.ID))
	}

	var stored []types.AuditEvent
	for _, ev := range audit.snapshot() {
		if ev.Action == "run.trace.start" {
			stored = append(stored, ev)
		}
	}
	if len(stored) != 1 || string(stored[0].Data) != "{}" {
		t.Fatalf("stored run.trace.start rows = %d (%s), want one with {}", len(stored), auditDump(audit.snapshot(), run.ID))
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var sent *types.AuditEvent
	for i := range sink.evs {
		if sink.evs[i].Action == "run.trace.start" {
			sent = &sink.evs[i]
		}
	}
	if sent == nil {
		t.Fatal("the sinks got no run.trace.start")
	}
	var data struct {
		CorrelationID string `json:"correlation_id"`
	}
	_ = json.Unmarshal(sent.Data, &data)
	gotTrace, gotSpan, ok := tracectx.Strict(data.CorrelationID)
	if !ok || gotTrace != callerTrace || gotSpan != callerSpan {
		t.Errorf("the sinks' run.trace.start carries %s (covered %v), want the caller's traceparent %s", sent.Data, lastCovered.Load(), tp)
	}
}

// A traced run that ends before its masking is complete still gets one root, without the caller's link: a queued
// run cancelled before it starts, and a run whose dispatch is refused before its masking manifest begins.
func TestTraceRoot_RunEndedBeforeMasking_PG(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	queue := newQueueEnv(t)
	queue.srv.cfg.TraceSpans = true
	if _, err := queue.pg.PutSiteConfig(context.Background(), types.SiteConfig{
		Runners: &types.RunnerSettings{Enabled: true}, FeatureSwitches: traceSite(true).FeatureSwitches}); err != nil {
		t.Fatal(err)
	}
	pool := queue.cappedPool("Night", 5)
	w := queue.admin(http.MethodPost, "/api/v1/runs", endBody("background", `"runner_pool_id":"`+pool.ID.String()+`"`+scheduleAt(time.Hour)))
	if w.Code != http.StatusCreated {
		t.Fatalf("queued create = %d %s", w.Code, w.Body)
	}
	id := runIDOf(t, w)
	if w := queue.admin(http.MethodPost, "/api/v1/runs/"+id.String()+"/kill", ""); w.Code != http.StatusAccepted {
		t.Fatalf("kill of the queued run = %d %s", w.Code, w.Body)
	}
	if _, starts, _, data := traceRows(queue.govEnv, id); starts != 1 || data != "{}" {
		t.Errorf("the cancelled queued run has %d run.trace.start rows (%s), want one with {}; events: %s",
			starts, data, auditDump(queue.h.audit.snapshot(), id))
	}

	const tp = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	l, srv, probe, audit, run := maskedDispatch(t, "") // no owner: the masking manifest cannot begin
	ctx := context.Background()
	run.TraceID = tracectx.NewTraceID()
	if _, err := l.pool.Exec(ctx, `UPDATE agent_runs SET correlation_id = $1, trace_id = $2 WHERE id = $3`, tp, run.TraceID, run.ID); err != nil {
		t.Fatal(err)
	}
	sink := &eventSink{}
	fan := sinks.NewFanout(sink)
	fan.EnrichRuns(func(ctx context.Context, id uuid.UUID) (string, bool, error) {
		return store.RunCorrelationID(ctx, l.pool, id)
	}, nil, srv.cfg.MaskManifests.Held)
	srv.cfg.Audit = sinkTee{recRecorder: audit, fan: fan}
	dispatchOf(srv, run, types.RunPolicySpec{})
	if probe.sawCreate {
		t.Fatal("a sandbox was created for a run whose masking manifest could not begin")
	}
	stored := 0
	for _, ev := range audit.snapshot() {
		if ev.RunID != nil && *ev.RunID == run.ID && ev.Action == "run.trace.start" {
			stored++
		}
	}
	if stored != 1 {
		t.Errorf("the refused run has %d stored run.trace.start rows, want one; events: %s", stored, auditDump(audit.snapshot(), run.ID))
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sent := 0
	for _, ev := range sink.evs {
		if ev.Action != "run.trace.start" {
			continue
		}
		sent++
		if strings.Contains(string(ev.Data), "correlation_id") {
			t.Errorf("the refused run's root carries %s, want no caller link before its masking is complete", ev.Data)
		}
	}
	if sent != 1 {
		t.Errorf("the sinks got %d run.trace.start rows for the refused run, want one", sent)
	}
}

// Two runs created with the same traceparent correlation id get two different trace ids, and neither is the caller's.
func TestCreateRun_TwoRunsOneCallerTrace_PG(t *testing.T) {
	e := traceEnv(t, true)
	const callerTrace = "0af7651916cd43dd8448eb211c80319c"
	corr := `,"correlation_id":"00-` + callerTrace + `-b7ad6b7169203331-01"}`
	var ids []string
	for range 2 {
		w := e.admin(http.MethodPost, "/api/v1/runs", traceRunBody+corr)
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", w.Code, w.Body)
		}
		run, err := e.pg.GetRun(context.Background(), runIDOf(t, w))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, run.TraceID)
	}
	if ids[0] == ids[1] || slices.Contains(ids, callerTrace) || !tracectx.ValidTraceID(ids[0]) || !tracectx.ValidTraceID(ids[1]) {
		t.Errorf("trace ids = %v, want two different minted ids, none the caller's", ids)
	}
}

// With the switch off a run has no trace id and no run.trace.start row.
func TestCreateRun_NoStartRowWhenUntraced_PG(t *testing.T) {
	e := traceEnv(t, false)
	w := e.admin(http.MethodPost, "/api/v1/runs", traceRunBody+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	id := runIDOf(t, w)
	run, err := e.pg.GetRun(context.Background(), id)
	if err != nil || run.TraceID != "" {
		t.Errorf("stored trace_id = %q (%v), want empty", run.TraceID, err)
	}
	if create, starts, _, _ := traceRows(e, id); create < 0 || starts != 0 {
		t.Errorf("run.create at %d, %d run.trace.start rows, want a create and none", create, starts)
	}
}

// startRowStore is bootReconcileStore that answers whether its run already has a run.trace.start row.
type startRowStore struct {
	*bootReconcileStore
	started bool
}

func (s *startRowStore) HasRunAuditEvent(_ context.Context, runID uuid.UUID, f store.AuditFilter) (bool, error) {
	return s.started && runID == s.run.ID && f == (store.AuditFilter{Action: "run.trace.start"}), nil
}

// A traced run left in STARTING by a wardynd that stopped mid-dispatch is ended by the undispatched reaper. It gets
// its root there, with no caller link, unless its masking completed before the stop and the root is already written.
func TestTraceRoot_StrandedStartingRunEndedByReconcile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		started bool
		want    int
	}{
		{"no root before the stop", false, 1},
		{"root written before the stop", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			run := execRun(t, "")
			run.State, run.SandboxRef, run.TraceID = types.RunStarting, "", tracectx.NewTraceID()
			run.CreatedAt = time.Now().UTC().Add(-undispatchedGrace - time.Minute)
			fake := &startRowStore{bootReconcileStore: &bootReconcileStore{run: run}, started: tc.started}
			cfg := baseTestConfig(h, fake)
			cfg.Runner = &fakeRunner{}
			cfg.Broker = h.broker
			cfg.TraceSpans = true
			srv := testServer(t, cfg)

			if err := srv.finalizeUndispatchedRuns(context.Background()); err != nil {
				t.Fatalf("finalizeUndispatchedRuns: %v", err)
			}
			if to, ok := fake.finalTransition(); !ok || to != types.RunFailed {
				t.Fatalf("the stranded run's end = %q (%v), want FAILED", to, ok)
			}
			roots := 0
			for _, ev := range h.audit.snapshot() {
				if ev.RunID != nil && *ev.RunID == run.ID && ev.Action == "run.trace.start" {
					roots++
					if strings.Contains(string(ev.Data), "correlation_id") {
						t.Errorf("the stranded run's root carries %s, want no caller link", ev.Data)
					}
				}
			}
			if roots != tc.want {
				t.Errorf("the stranded run has %d run.trace.start rows, want %d; events: %s", roots, tc.want, auditDump(h.audit.snapshot(), run.ID))
			}
		})
	}
}
