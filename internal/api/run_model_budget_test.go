// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func budgetCeiling(tokens, rpm int, models ...string) governanceCeiling {
	return governanceCeiling{
		Unit:   &ResolvedUnit{ID: uuid.New(), Name: "Contractors"},
		Limits: types.GovernanceLimits{MaxRunModelTokens: tokens, MaxRunModelRequestsPerMinute: rpm, AllowedModels: models},
	}
}

// budgetedDispatch runs the real LLM phase for k's happy path with budget on the run.
func budgetedDispatch(t *testing.T, k joinKind, budget modelBudgetLimit, limit allowedModelsLimit) (dispatchLLMPlan, bool, *subStore) {
	t.Helper()
	p := k.record(joinScenario{name: "happy", stored: true, chosen: true})
	h, st, sec := subHarness(t, p)
	h.srv.cfg.AWSSSOProxyInject = true
	st.run.Agent = k.agent
	for _, part := range []string{providerKeyPart, providerOAuthPart, providerSSOPart} {
		_ = sec.For(subOwner).Delete(context.Background(), providerSecretName(p.UID, part))
	}
	if err := k.store(sec.For(subOwner), p); err != nil {
		t.Fatal(err)
	}
	plan, ok := h.srv.resolveLLMInjections(context.Background(), st.run, dispatchParams{modelBudget: budget, modelLimit: limit}, &types.RunPolicySpec{},
		map[string]string{}, nil, joinProxyURL, artifactRedirectPlan{}, false, st.site, true, false, bedrockCredUngraded())
	return plan, ok, st
}

func joinKindOf(t *testing.T, kind types.ModelProviderKind) joinKind {
	t.Helper()
	for _, k := range joinKinds() {
		if k.p.Kind == kind {
			return k
		}
	}
	t.Fatalf("no join fixture for %s", kind)
	return joinKind{}
}

// A profile's budget reaches the dispatched run: the limit, the proxy's config for it, and the interception a
// budgeted run needs so its proxy reads each model call (a CA, and a terminated vendor host).
func TestModelBudgetDispatchCarriesBudget(t *testing.T) {
	c := budgetCeiling(1000, 30)
	d := ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded())
	if d.modelBudget != (modelBudgetLimit{tokens: 1000, rpm: 30}) {
		t.Fatalf("dispatch ceiling budget = %+v, want 1000 tokens and 30 a minute", d.modelBudget)
	}
	if got := d.modelBudget.proxyConfig(); got == nil || *got != (proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 30}) {
		t.Fatalf("proxy budget = %+v, want {1000, 30, 0}", got)
	}
	plan, ok, st := budgetedDispatch(t, joinKindOf(t, types.ModelProviderAnthropicAPIKey), d.modelBudget, allowedModelsLimit{})
	if !ok {
		t.Fatalf("dispatch refused: %q", st.failed)
	}
	if !plan.mitmLLM || plan.mitmCAKeyPEM == "" || plan.mitmCACertPEM == "" {
		t.Errorf("a budgeted run: mitm_llm=%v ca=%v, want interception on with the per-run CA", plan.mitmLLM, plan.mitmCAKeyPEM != "")
	}
	cfg := runner.ProxyConfigOf(st.run.ID, runner.ProxyConfig{MITMCACertPEM: plan.mitmCACertPEM, MITMCAKeyPEM: plan.mitmCAKeyPEM, MITMLLM: plan.mitmLLM,
		ModelBudget: d.modelBudget.proxyConfig()}, runner.ProxyListenPort)
	if cfg.ModelBudget == nil || *cfg.ModelBudget != (proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 30}) {
		t.Errorf("the proxy config's budget = %+v", cfg.ModelBudget)
	}
	// A rate-only budget needs the same interception: the proxy refuses an opaque tunnel to a model host under any
	// budget, so a budgeted run whose model hosts were not read could reach none of them.
	plan, ok, st = budgetedDispatch(t, joinKindOf(t, types.ModelProviderAnthropicAPIKey), modelBudgetLimit{rpm: 30}, allowedModelsLimit{})
	if !ok || !plan.mitmLLM || plan.mitmCAKeyPEM == "" {
		t.Errorf("a rate-only budget: ok=%v mitm_llm=%v ca=%v (failed %q), want interception on", ok, plan.mitmLLM, plan.mitmCAKeyPEM != "", st.failed)
	}
	// With no budget the dispatch is what it was.
	plan, ok, st = budgetedDispatch(t, joinKindOf(t, types.ModelProviderAnthropicAPIKey), modelBudgetLimit{}, allowedModelsLimit{})
	if !ok || plan.mitmLLM || plan.mitmCAKeyPEM != "" {
		t.Errorf("no budget: ok=%v mitm_llm=%v ca=%v (failed %q), want no interception", ok, plan.mitmLLM, plan.mitmCAKeyPEM != "", st.failed)
	}
}

// An operator's ceiling (no profile) and a member with no profile get no budget, whatever the limits say.
func TestModelBudgetOperatorUnbound(t *testing.T) {
	limits := types.GovernanceLimits{MaxRunModelTokens: 1000, MaxRunModelRequestsPerMinute: 30}
	for name, c := range map[string]governanceCeiling{
		"operator":          {Operator: true, Limits: limits},
		"member no profile": {Limits: limits},
	} {
		if got := modelBudgetOf(c); got.set() || got.proxyConfig() != nil {
			t.Errorf("%s: budget = %+v, want none", name, got)
		}
		if d := ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded()); d.modelBudget.set() {
			t.Errorf("%s: dispatch ceiling budget = %+v, want none", name, d.modelBudget)
		}
	}
	if got := modelBudgetOf(budgetCeiling(0, 0)); got.set() || got.proxyConfig() != nil {
		t.Errorf("a profile with no budget: %+v", got)
	}
	if got := modelBudgetOf(budgetCeiling(0, 5)); !got.set() || got.proxyConfig().MaxTokens != 0 || got.proxyConfig().RequestsPerMinute != 5 {
		t.Errorf("a rate-only budget: %+v", got)
	}
}

func budgetStepRun(s *Server, c governanceCeiling, primary runProviderChoice, set ...harnessChoice) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f := &runFold{w: w, r: httptest.NewRequest(http.MethodPost, "/", nil), req: &createRunRequest{}, ceiling: c, mpChoice: primary, harnessChoices: set}
	if s.stepModelBudgetMetered(f, &foldRecorder{}) {
		w.Code = 0 // passed: nothing was written
	}
	return w
}

// The doors refuse a budgeted run whose chosen Amazon Bedrock sign-in the sandbox signs itself, with the
// budget's own reason; a run with no budget passes. Dispatch fails a run that reached it another way, with
// the same sentence.
func TestModelBudgetUncheckedBedrockRefused(t *testing.T) {
	sso := brSSOProvider()
	sso.Name = "Corp Bedrock"
	ssoChoice := runProviderChoice{chosen: true, provider: sso}
	w := budgetStepRun(&Server{}, budgetCeiling(1000, 0), ssoChoice)
	if w.Code != http.StatusForbidden || reasonOf(t, w) != reasonModelBudgetUnmetered ||
		!strings.Contains(w.Body.String(), "Corp Bedrock") || !strings.Contains(w.Body.String(), "sets a model budget") {
		t.Errorf("door answer %d %s", w.Code, w.Body.String())
	}
	if w := budgetStepRun(&Server{}, budgetCeiling(0, 30), ssoChoice); w.Code != http.StatusForbidden {
		t.Errorf("a rate-only budget on a provider the proxy cannot read: answer %d, want 403", w.Code)
	}
	if w := budgetStepRun(&Server{}, budgetCeiling(0, 0), ssoChoice); w.Code != 0 {
		t.Errorf("no budget: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	key := runProviderChoice{chosen: true, provider: types.ModelProvider{ID: "anthropic-key", Kind: types.ModelProviderAnthropicAPIKey}}
	if w := budgetStepRun(&Server{}, budgetCeiling(1000, 30), key); w.Code != 0 {
		t.Errorf("a provider the proxy counts: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	if w := budgetStepRun(&Server{}, budgetCeiling(1000, 30), key, harnessChoice{harness: "codex-cli", choice: ssoChoice}); w.Code != http.StatusForbidden {
		t.Errorf("an included harness's provider: answer %d, want 403", w.Code)
	}
	k := joinKindOf(t, types.ModelProviderBedrockSSO)
	_, ok, st := budgetedDispatch(t, k, modelBudgetLimit{tokens: 1000}, allowedModelsLimit{})
	want := fmt.Sprintf(modelBudgetUncheckedMsg, cmp.Or(k.p.Name, k.p.ID))
	if ok || st.failed != want {
		t.Errorf("dispatch ok=%v failed=%q, want the run refused with %q", ok, st.failed, want)
	}
}

// Amazon Bedrock through a gateway address under a token budget is refused at the door unless the profile
// lists allowed models; with a list, or with only a rate, it passes. Dispatch agrees.
func TestModelBudgetBedrockGatewayRefused(t *testing.T) {
	gw := brBearerProvider()
	gw.Name = "Corp Gateway"
	gw.Bedrock.BaseURL = "https://bedrock-gateway.corp.example/bedrock"
	choice := runProviderChoice{chosen: true, provider: gw}
	w := budgetStepRun(&Server{}, budgetCeiling(1000, 0), choice)
	if w.Code != http.StatusForbidden || reasonOf(t, w) != reasonModelBudgetUnmetered || !strings.Contains(w.Body.String(), fmt.Sprintf(modelBudgetGatewayMsg, "Corp Gateway")) {
		t.Errorf("no list: answer %d %s", w.Code, w.Body.String())
	}
	if w := budgetStepRun(&Server{}, budgetCeiling(1000, 0, "model-a"), choice); w.Code != 0 {
		t.Errorf("with an allowed-models list: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	if w := budgetStepRun(&Server{}, budgetCeiling(0, 30), choice); w.Code != 0 {
		t.Errorf("a rate-only budget: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	// AWS's own regional endpoint has no gateway to carry.
	own := brBearerProvider()
	own.Bedrock.BaseURL = ""
	if w := budgetStepRun(&Server{}, budgetCeiling(1000, 0), runProviderChoice{chosen: true, provider: own}); w.Code != 0 {
		t.Errorf("no gateway address: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	k := joinKindOf(t, types.ModelProviderBedrockBearer)
	k.p.Bedrock = &types.BedrockSettings{Region: "us-west-2", BaseURL: "https://bedrock-gateway.corp.example/bedrock"}
	k.p.ID, k.p.UID, k.grantHost = "bedrock-gateway", "uid-bgw", "bedrock-gateway.corp.example"
	_, ok, st := budgetedDispatch(t, k, modelBudgetLimit{tokens: 1000}, allowedModelsLimit{})
	if want := fmt.Sprintf(modelBudgetGatewayMsg, k.p.ID); ok || st.failed != want {
		t.Errorf("dispatch ok=%v failed=%q, want the run refused with %q", ok, st.failed, want)
	}
	if _, ok, st = budgetedDispatch(t, k, modelBudgetLimit{tokens: 1000}, testModelLimit()); !ok {
		t.Errorf("dispatch with an allowed-models list refused: %q", st.failed)
	}
}

// A token budget on a deployment that counts no tokens is refused at the door; a rate-only budget passes.
func TestModelBudgetUsageOffRefused(t *testing.T) {
	s := New(Config{ModelUsageOff: true})
	key := runProviderChoice{chosen: true, provider: types.ModelProvider{ID: "anthropic-key", Kind: types.ModelProviderAnthropicAPIKey}}
	w := budgetStepRun(s, budgetCeiling(1000, 30), key)
	if w.Code != http.StatusForbidden || reasonOf(t, w) != reasonModelBudgetUnmetered || !strings.Contains(w.Body.String(), "WARDYN_MODEL_USAGE=off") {
		t.Errorf("tokens with usage off: answer %d %s", w.Code, w.Body.String())
	}
	if w := budgetStepRun(s, budgetCeiling(0, 30), key); w.Code != 0 {
		t.Errorf("a rate-only budget with usage off: answer %d %s, want a pass", w.Code, w.Body.String())
	}
	if w := budgetStepRun(New(Config{}), budgetCeiling(1000, 30), key); w.Code != 0 {
		t.Errorf("usage on: answer %d %s, want a pass", w.Code, w.Body.String())
	}
}

// budgetUsageStore is a store that keeps a run's model usage summary (store.ModelUsageStore) and fails on demand.
type budgetUsageStore struct {
	unsupportedRunStore
	sum store.ModelUsageSummary
	err error
}

func (budgetUsageStore) InsertModelUsage(context.Context, uuid.UUID, egress.ModelUsage, string, time.Time, string) (bool, error) {
	return true, nil
}

func (s budgetUsageStore) RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error) {
	return s.sum, s.err
}

func (budgetUsageStore) RunOpaqueTunnels(context.Context, uuid.UUID) (int64, error) { return 0, nil }

func budgetSeedServer(st store.Store, usageOff bool) (*Server, *recRecorder) {
	rec := &recRecorder{}
	return New(Config{Store: st, Audit: rec, ModelUsageOff: usageOff}), rec
}

func budgetRun() types.AgentRun { return types.AgentRun{ID: uuid.New(), CreatedBy: "alice"} }

func seedOf(t *testing.T, s *Server, cfg *proxy.Config) *reviveError {
	t.Helper()
	return s.seedModelBudget(context.Background(), budgetRun(), cfg, types.ActorHuman, "alice")
}

// A revived run's proxy starts with the tokens the run's stored rows add up to: Anthropic's cache tokens
// count beside its input, OpenAI's input already holds its cached tokens.
func TestModelBudgetReviveSeeds(t *testing.T) {
	st := budgetUsageStore{sum: store.ModelUsageSummary{Groups: []store.ModelUsageGroup{
		{Vendor: "anthropic", Host: "api.anthropic.com", Model: "m", Input: 100, Output: 50, CacheRead: 30, CacheWrite: 20, Calls: 2},
		{Vendor: "openai", Host: "api.openai.com", Model: "o", Input: 200, Output: 40, CacheRead: 150, Calls: 1},
	}}}
	s, _ := budgetSeedServer(st, false)
	cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 10000, RequestsPerMinute: 30}}
	if rerr := seedOf(t, s, cfg); rerr != nil {
		t.Fatalf("seed refused: %+v", rerr)
	}
	if want := int64(100 + 50 + 30 + 20 + 200 + 40); cfg.ModelBudget.SpentTokens != want {
		t.Errorf("SpentTokens = %d, want %d", cfg.ModelBudget.SpentTokens, want)
	}
	// A stored value larger than the sum is kept: the seed never refunds.
	cfg = &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 10000, SpentTokens: 5000}}
	if rerr := seedOf(t, s, cfg); rerr != nil || cfg.ModelBudget.SpentTokens != 5000 {
		t.Errorf("a larger stored value: refusal %+v, SpentTokens = %d, want 5000", rerr, cfg.ModelBudget.SpentTokens)
	}
	// No budget, and a rate-only budget, read nothing.
	failing, _ := budgetSeedServer(budgetUsageStore{err: fmt.Errorf("down")}, false)
	for name, c := range map[string]*proxy.Config{"no budget": {}, "rate only": {ModelBudget: &proxy.ModelBudgetConfig{RequestsPerMinute: 30}}} {
		if rerr := seedOf(t, failing, c); rerr != nil {
			t.Errorf("%s: refused %+v, want nothing read", name, rerr)
		}
	}
}

// A run whose rows hold an answer that could not be counted, or a stream cut early, has its budget ended
// by the proxy; a revive or move keeps it ended. Rows that were all counted give their sum.
func TestReviveSeedKeepsUncountedExhaustion(t *testing.T) {
	counted := store.ModelUsageGroup{Vendor: "anthropic", Host: "api.anthropic.com", Model: "m", Input: 100, Output: 50, Calls: 1}
	for name, tc := range map[string]struct {
		groups []store.ModelUsageGroup
		want   int64
	}{
		"uncounted row": {[]store.ModelUsageGroup{counted, {Vendor: "openai", Host: "api.openai.com", Model: "o", Calls: 1, UncountedCalls: 1}}, 10000},
		"partial row":   {[]store.ModelUsageGroup{counted, {Vendor: "openai", Host: "api.openai.com", Model: "o", Input: 5, Calls: 1, PartialCalls: 1}}, 10000},
		"counted only":  {[]store.ModelUsageGroup{counted}, 150},
	} {
		s, _ := budgetSeedServer(budgetUsageStore{sum: store.ModelUsageSummary{Groups: tc.groups}}, false)
		cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 10000}}
		if rerr := seedOf(t, s, cfg); rerr != nil || cfg.ModelBudget.SpentTokens != tc.want {
			t.Errorf("%s: refusal %+v, SpentTokens = %d, want %d", name, rerr, cfg.ModelBudget.SpentTokens, tc.want)
		}
	}
}

// A usage read that fails (or a store that keeps none) refuses the revive 503 with its own reason, and the
// refusal is audited.
func TestModelBudgetReviveSeedReadFails(t *testing.T) {
	for name, st := range map[string]store.Store{
		"read fails":    budgetUsageStore{err: fmt.Errorf("down")},
		"no usage kept": unsupportedRunStore{},
	} {
		s, rec := budgetSeedServer(st, false)
		cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 10000}}
		rerr := seedOf(t, s, cfg)
		if rerr == nil || rerr.status != http.StatusServiceUnavailable || rerr.reason != reasonReviveModelBudgetUnread {
			t.Fatalf("%s: refusal = %+v, want 503 %s", name, rerr, reasonReviveModelBudgetUnread)
		}
		if ev := rec.snapshot(); len(ev) != 1 || ev[0].Action != "run.revive" || ev[0].Outcome != "denied" {
			t.Errorf("%s: audit rows = %+v, want one denied run.revive", name, ev)
		}
	}
}

// With usage off after dispatch the store stopped taking rows, so a seed would refund what the run spent:
// the revive of a token-budgeted run is refused, and a rate-only run is not.
func TestModelBudgetReviveUsageOff(t *testing.T) {
	s, rec := budgetSeedServer(budgetUsageStore{}, true)
	cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 10000}}
	rerr := seedOf(t, s, cfg)
	if rerr == nil || rerr.status != http.StatusConflict || rerr.reason != reasonModelBudgetUnmetered || rerr.msg != modelBudgetUsageOffMsg {
		t.Fatalf("refusal = %+v, want 409 %s", rerr, reasonModelBudgetUnmetered)
	}
	if len(rec.snapshot()) != 1 {
		t.Errorf("audit rows = %d, want one denied row", len(rec.snapshot()))
	}
	if rerr := seedOf(t, s, &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{RequestsPerMinute: 30}}); rerr != nil {
		t.Errorf("a rate-only budget was refused: %+v", rerr)
	}
	if rerr := s.reviveHoldOrBudgetRefusal(context.Background(), budgetRun(), cfg, types.ActorHuman, "alice"); rerr == nil || rerr.reason != reasonModelBudgetUnmetered {
		t.Errorf("the revive's hold-or-budget step = %+v, want the budget's refusal", rerr)
	}
}

// A budget alone puts the gateway's interception entry back on a revive, as a model list does, so the proxy
// reads the gateway's calls; the local copy carries the budget too.
func TestModelBudgetReviveKeepsGatewayEntry(t *testing.T) {
	const gw = "llm-gw.corp.example"
	for name, tc := range map[string]struct {
		budget *proxy.ModelBudgetConfig
		want   []string
	}{
		"budget": {&proxy.ModelBudgetConfig{MaxTokens: 1000}, []string{gw + ":443"}},
		"none":   {nil, nil},
	} {
		cfg := &proxy.Config{ModelBudget: tc.budget, LLMUpstreams: map[string]string{"claude-code": "https://" + gw}, MITMHosts: []string{gw + ":443", "other.example:443"}}
		(&Server{}).pruneUnpairedInterception(cfg)
		if !slices.Equal(cfg.MITMHosts, tc.want) {
			t.Errorf("%s: MITM hosts = %v, want %v", name, cfg.MITMHosts, tc.want)
		}
	}
	cfg := proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 30, SpentTokens: 7}}
	if pc := localStoredSpec(cfg).ProxyConfig; pc.ModelBudget == nil || *pc.ModelBudget != *cfg.ModelBudget {
		t.Errorf("the local revive's copy dropped the budget: %+v", pc.ModelBudget)
	}
}

// The organisation side of a via_org run never sees a model call of a budgeted run: its config carries no budget.
func TestViaOrgConfigDropsModelBudget(t *testing.T) {
	const host = "dev.azure.com"
	srv, ls, _, run := localDispatchFixture(t, types.PlacementLocal)
	ctx := context.Background()
	ls.dispatchTestStore.grants = []types.CredentialGrant{adoViaOrgGrantRow(run.ID, host)}
	caCert, caKey, err := generateRunCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	laptop := runner.ProxyConfig{RunToken: "run-token", ControlPlaneURL: "http://127.0.0.1:9", MITMCACertPEM: string(caCert), MITMCAKeyPEM: string(caKey),
		ViaOrgRoutes: []proxy.ViaOrgRoute{{GrantID: ls.dispatchTestStore.grants[0].ID, Host: host}},
		ModelBudget:  &proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 30}}
	if err := srv.keepRunProxyConfig(ctx, run.ID, laptop); err != nil {
		t.Fatal(err)
	}
	cfg, err := srv.viaOrgEngineConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ModelBudget != nil {
		t.Errorf("the organisation's config carries the budget %+v", cfg.ModelBudget)
	}
}

// renewUsageStore is renewStore that also keeps the run's model usage.
type renewUsageStore struct {
	*renewStore
	sum store.ModelUsageSummary
	err error
}

func (*renewUsageStore) InsertModelUsage(context.Context, uuid.UUID, egress.ModelUsage, string, time.Time, string) (bool, error) {
	return true, nil
}

func (s *renewUsageStore) RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error) {
	return s.sum, s.err
}

func (*renewUsageStore) RunOpaqueTunnels(context.Context, uuid.UUID) (int64, error) { return 0, nil }

// A renewal's answer carries the tokens of the run's stored usage rows, the most there can be once an answer could
// not be counted, and no key when nothing is stored. A read that fails gives no token, retryable.
func TestTokenRenewCarriesTheSpentTokens(t *testing.T) {
	counted := store.ModelUsageGroup{Vendor: "anthropic", Input: 300, Output: 100, Calls: 1}
	for name, tc := range map[string]struct {
		groups []store.ModelUsageGroup
		err    error
		code   int
		want   int64
	}{
		"nothing stored": {code: http.StatusOK},
		"counted rows":   {groups: []store.ModelUsageGroup{counted}, code: http.StatusOK, want: 400},
		"an uncounted row": {groups: []store.ModelUsageGroup{counted, {Vendor: "openai", Calls: 1, UncountedCalls: 1}},
			code: http.StatusOK, want: math.MaxInt64},
		"unreadable": {err: context.DeadlineExceeded, code: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			runID := uuid.New()
			st := &renewUsageStore{renewStore: &renewStore{run: types.AgentRun{ID: runID}, state: types.RunRunning},
				sum: store.ModelUsageSummary{Groups: tc.groups}, err: tc.err}
			w := do(t, New(baseTestConfig(h, st)), http.MethodPost, "/api/v1/internal/token/renew", h.mintRunToken(t, runID), "")
			if w.Code != tc.code {
				t.Fatalf("renew: %d %s, want %d", w.Code, w.Body.String(), tc.code)
			}
			if tc.code != http.StatusOK {
				if got := errorReason(w); got != reasonRunRenewReadFailed {
					t.Errorf("reason = %q, want %q", got, reasonRunRenewReadFailed)
				}
				return
			}
			var got tokenRenewResponse
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.SpentTokens != tc.want || strings.Contains(w.Body.String(), "spent_tokens") != (tc.want > 0) {
				t.Errorf("answer %s, want %d spent tokens", w.Body.String(), tc.want)
			}
		})
	}
}
