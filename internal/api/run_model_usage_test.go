// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const decisionsPath = "/api/v1/internal/decisions"

func usageDecisionBody(u egress.ModelUsage, bodyRunID uuid.UUID) string {
	return fmt.Sprintf(`{"request":{"run_id":%q,"host":%q,"method":"POST","path":"/v1/messages"},"decision":"allow","rule_source":"llm:usage",`+
		`"usage":{"call_id":%q,"vendor":%q,"host":%q,"model":%q,"input_tokens":%d,"output_tokens":%d,"cache_read_tokens":%d,"cache_write_tokens":%d,"reasoning_tokens":%d,"state":%q,"reason":%q}}`,
		bodyRunID, u.Host, u.CallID, u.Vendor, u.Host, u.Model, u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning, u.State, u.Reason)
}

func egressRows(h *harness) (n int) {
	for _, ev := range h.audit.snapshot() {
		if strings.HasPrefix(ev.Action, "egress.") {
			n++
		}
	}
	return n
}

// One metered call is one decision row plus one usage row: the allow decision is an egress.allow audit row,
// and the llm:usage record is stored as usage and writes no second egress row.
func TestInternalDecision_MeteredCallIsOneDecisionRowAndOneUsageRow(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)

	allow := `{"request":{"host":"api.anthropic.com","port":443,"method":"POST","path":"/v1/messages"},"decision":"allow","rule_source":"brokered:llm"}`
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, allow); w.Code != http.StatusAccepted {
		t.Fatalf("allow row: %d %s", w.Code, w.Body.String())
	}
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "api.anthropic.com", Model: "claude-x", Input: 12, Output: 7, State: "counted"}
	// The body names another run: the row belongs to the token's run.
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, uuid.New())); w.Code != http.StatusAccepted {
		t.Fatalf("usage row: %d %s", w.Code, w.Body.String())
	}
	if n := egressRows(h); n != 1 {
		t.Fatalf("egress decision rows = %d, want exactly 1 for one metered call", n)
	}
	if got := us.rows[runID]; len(got) != 1 || got[0].CallID != u.CallID || got[0].Input != 12 {
		t.Fatalf("usage rows for the token's run = %+v, want the one record", got)
	}
	if len(us.rows) != 1 {
		t.Fatalf("a usage row was stored under a run id from the body: %v", us.rows)
	}
}

// A usage record is not agent activity: it does not move the idle clock.
func TestInternalDecision_UsageRecordDoesNotTouchTheIdleClock(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "openai", Host: "api.openai.com", State: "uncounted", Reason: "no_usage"}
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, runID)); w.Code != http.StatusAccepted {
		t.Fatalf("usage row: %d", w.Code)
	}
	srv.lastTouchMu.Lock()
	_, touched := srv.lastTouch[runID]
	srv.lastTouchMu.Unlock()
	if touched {
		t.Fatal("a usage record touched the run's idle clock")
	}
}

// A retried POST stores the call once and counts its tokens once.
func TestInternalDecision_RetriedUsageRecordCountsOnce(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "api.anthropic.com", Model: "claude-x", Input: 100, Output: 50, CacheRead: 9, State: "counted"}
	for range 3 {
		if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, runID)); w.Code != http.StatusAccepted {
			t.Fatalf("usage row: %d", w.Code)
		}
	}
	if len(us.rows[runID]) != 1 {
		t.Fatalf("stored %d times", len(us.rows[runID]))
	}
	m := do(t, srv, http.MethodGet, "/metrics", adminToken, "").Body.String()
	for _, want := range []string{
		`wardyn_model_tokens_total{vendor="anthropic",direction="input"} 100`,
		`wardyn_model_tokens_total{vendor="anthropic",direction="output"} 50`,
		`wardyn_model_tokens_total{vendor="anthropic",direction="cache_read"} 9`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}

// A vendor outside the closed set counts under other, so the series count stays fixed.
func TestInternalDecision_UnknownVendorCountsUnderOther(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "made-up-" + uuid.NewString()[:6], Host: "x.example", Input: 4, State: "counted"}
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, runID)); w.Code != http.StatusAccepted {
		t.Fatalf("usage row: %d", w.Code)
	}
	if m := do(t, srv, http.MethodGet, "/metrics", adminToken, "").Body.String(); !strings.Contains(m, `wardyn_model_tokens_total{vendor="other",direction="input"} 4`) || strings.Contains(m, "made-up") {
		t.Errorf("an unknown vendor must count under other:\n%s", m)
	}
}

// A record that is not a count (a state outside the closed set, a negative number) is refused.
func TestInternalDecision_InvalidUsageRecordIsRefused(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	for _, u := range []egress.ModelUsage{
		{CallID: uuid.New(), Vendor: "anthropic", Host: "h", State: "guessed"},
		{CallID: uuid.New(), Vendor: "anthropic", Host: "h", State: "counted", Input: -1},
		{Vendor: "anthropic", Host: "h", State: "counted"},
	} {
		if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, runID)); w.Code != http.StatusBadRequest {
			t.Errorf("%+v: code %d, want 400", u, w.Code)
		}
	}
	if len(us.rows) != 0 {
		t.Fatalf("an invalid record was stored: %v", us.rows)
	}
}

// WARDYN_MODEL_USAGE=off: the server accepts the record and stores and counts nothing.
func TestInternalDecision_OptOutStoresNothing(t *testing.T) {
	srv, us, h := newUsageHarness(t, func(c *Config) { c.ModelUsageOff = true })
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "api.anthropic.com", Input: 5, State: "counted"}
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, usageDecisionBody(u, runID)); w.Code != http.StatusAccepted {
		t.Fatalf("usage row: %d", w.Code)
	}
	if len(us.rows) != 0 || egressRows(h) != 0 {
		t.Fatalf("with the opt-out on: %d usage rows, %d egress rows", len(us.rows), egressRows(h))
	}
	if m := do(t, srv, http.MethodGet, "/metrics", adminToken, "").Body.String(); strings.Contains(m, "wardyn_model_tokens_total") {
		t.Error("tokens were counted with the opt-out on")
	}
}

// The view sums by model, names the provider row whose address the host is, falls back to the host, keeps
// the five counts and the uncounted reasons apart, and reports the opaque tunnels.
func TestRunModelUsage_AggregatesByModelAndMapsProvider(t *testing.T) {
	srv, us, _ := newUsageHarness(t)
	us.tunnels = 2
	us.authzStore.siteCfg = types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{
		{ID: "corp-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://llm.corp.example/v1"},
	}}}
	id := seedUsageRun(us, "owner-sub", "corp-gw")
	us.rows[id] = append(us.rows[id], []egress.ModelUsage{
		{CallID: uuid.New(), Vendor: "anthropic", Host: "llm.corp.example", Model: "claude-x", Input: 10, Output: 5, CacheRead: 3, CacheWrite: 2, State: "counted"},
		{CallID: uuid.New(), Vendor: "anthropic", Host: "llm.corp.example", Model: "claude-x", Input: 1, Output: 1, State: "partial", Reason: "stream_cut"},
		{CallID: uuid.New(), Vendor: "openai", Host: "api.openai.com", Model: "gpt-x", Input: 20, Reasoning: 4, State: "counted"},
		{CallID: uuid.New(), Vendor: "openai", Host: "api.openai.com", Model: "gpt-x", State: "uncounted", Reason: "stream_without_usage"},
	}...)
	owner := ssoSession(t, "owner-sub", "owner@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs/"+id.String()+"/model-usage", owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	var v ModelUsageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.OpaqueTunnels != 2 || v.UpdatedAt == nil {
		t.Errorf("tunnels %d, updated_at %v", v.OpaqueTunnels, v.UpdatedAt)
	}
	if v.Totals.InputTokens != 31 || v.Totals.OutputTokens != 6 || v.Totals.CacheReadTokens != 3 || v.Totals.CacheWriteTokens != 2 ||
		v.Totals.ReasoningTokens != 4 || v.Totals.Calls != 4 || v.Totals.UncountedCalls != 1 || v.Totals.PartialCalls != 1 {
		t.Errorf("totals: %+v", v.Totals)
	}
	if len(v.ByModel) != 2 {
		t.Fatalf("by_model: %+v", v.ByModel)
	}
	claude, gpt := v.ByModel[0], v.ByModel[1]
	if claude.Provider != "corp-gw" || claude.Model != "claude-x" || claude.Calls != 2 || claude.InputTokens != 11 {
		t.Errorf("claude: %+v", claude)
	}
	if gpt.Provider != "api.openai.com" || gpt.UncountedReasons["stream_without_usage"] != 1 || claude.UncountedReasons == nil {
		t.Errorf("gpt: %+v", gpt)
	}
}

// A run that has no usage answers an empty list (not null) and zero totals.
func TestRunModelUsage_EmptyRunIsEmptyNotNull(t *testing.T) {
	srv, us, _ := newUsageHarness(t)
	id := seedUsageRun(us, "owner-sub", "")
	owner := ssoSession(t, "owner-sub", "owner@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs/"+id.String()+"/model-usage", owner, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"by_model":[]`) || !strings.Contains(w.Body.String(), `"opaque_tunnels":0`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// Totals of max-1 and max add exactly. A line that would take a total past an int64 is shown as not counted, in
// its line and in the totals, never as a wrapped or cut figure.
func TestBuildModelUsageView_TotalsAtTheInt64Edge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second int64
		total  int64
		over   bool
	}{
		{"max-1", math.MaxInt64 - 2, math.MaxInt64 - 1, false},
		{"max", math.MaxInt64 - 1, math.MaxInt64, false},
		{"max+1", math.MaxInt64, 1, true},
	} {
		v := buildModelUsageView(store.ModelUsageSummary{Groups: []store.ModelUsageGroup{
			{Vendor: "anthropic", Host: "h", Model: "a", Input: 1, Output: 2, Calls: 1},
			{Vendor: "anthropic", Host: "h", Model: "b", Input: tc.second, Output: 3, Calls: 2, PartialCalls: 1},
		}}, 0, nil)
		b := v.ByModel[1]
		if v.Totals.InputTokens != tc.total || v.Totals.Calls != 3 {
			t.Errorf("%s: totals %+v, want input %d over 3 calls", tc.name, v.Totals, tc.total)
		}
		if !tc.over && (b.InputTokens != tc.second || b.UncountedCalls != 0 || v.Totals.OutputTokens != 5 || v.Totals.PartialCalls != 1) {
			t.Errorf("%s: line %+v, totals %+v, want both lines counted", tc.name, b, v.Totals)
		}
		if tc.over && (b.InputTokens != 0 || b.OutputTokens != 0 || b.PartialCalls != 0 || b.UncountedCalls != 2 ||
			b.UncountedReasons[store.UncountedReasonOutOfRange] != 2 || v.Totals.OutputTokens != 2 || v.Totals.UncountedCalls != 2) {
			t.Errorf("%s: line %+v, totals %+v, want the second line's 2 calls not counted", tc.name, b, v.Totals)
		}
	}
}

// A token series at max-1 does not take a count that would pass an int64, neither wrapped nor cut to max, and
// still takes one that reaches max exactly.
func TestModelTokens_SeriesAtTheInt64Edge(t *testing.T) {
	m := &metrics{}
	add := func(n int64) int64 {
		m.modelTokens(egress.ModelUsage{Vendor: "anthropic", Input: n})
		return m.modelTok[[2]string{"anthropic", "input"}]
	}
	if got := add(math.MaxInt64 - 1); got != math.MaxInt64-1 {
		t.Fatalf("max-1: series %d", got)
	}
	if got := add(2); got != math.MaxInt64-1 {
		t.Fatalf("max+1: series %d, want the count left out and the series at max-1", got)
	}
	if got := add(1); got != math.MaxInt64 {
		t.Fatalf("max: series %d", got)
	}
	var out strings.Builder
	m.writeModelTokens(&out)
	if !strings.Contains(out.String(), `wardyn_model_tokens_total{vendor="anthropic",direction="input"} 9223372036854775807`+"\n") {
		t.Errorf("metrics:\n%s", out.String())
	}
}

// providerServesHost: a key kind with no address of its own serves the vendor's host.
func TestProviderServesHost(t *testing.T) {
	for _, tc := range []struct {
		p    types.ModelProvider
		host string
		want bool
	}{
		{types.ModelProvider{Kind: types.ModelProviderAnthropicAPIKey}, "api.anthropic.com", true},
		{types.ModelProvider{Kind: types.ModelProviderAnthropicAPIKey, BaseURL: "https://gw.example"}, "api.anthropic.com", false},
		{types.ModelProvider{Kind: types.ModelProviderAnthropicAPIKey, BaseURL: "https://gw.example"}, "GW.example", true},
		{types.ModelProvider{Kind: types.ModelProviderOpenAIAPIKey}, "api.openai.com", true},
		{types.ModelProvider{Kind: types.ModelProviderBedrockBearer, Bedrock: &types.BedrockSettings{Region: "us-east-1"}}, "bedrock-runtime.us-east-1.amazonaws.com", true},
		{types.ModelProvider{Kind: types.ModelProviderBedrockSSO, Bedrock: &types.BedrockSettings{BaseURL: "https://bedrock.corp.example"}}, "bedrock.corp.example", true},
		{types.ModelProvider{Kind: types.ModelProviderAzureFoundry, Azure: &types.AzureSettings{Endpoint: "https://r.services.ai.azure.com"}}, "r.services.ai.azure.com", true},
		{types.ModelProvider{Kind: types.ModelProviderOpenAIAPIKey}, "api.anthropic.com", false},
		// An alias host's calls are metered under the alias name: they are the provider's that lists it.
		{types.ModelProvider{Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.example", AliasHosts: []string{"gw-alt.example"}}, "gw-alt.example", true},
		{types.ModelProvider{Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.example", AliasHosts: []string{"gw-alt.example"}}, "GW-Alt.example.", true},
		{types.ModelProvider{Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.example", AliasHosts: []string{"gw-alt.example"}}, "other.example", false},
	} {
		if got := providerServesHost(tc.p, tc.host); got != tc.want {
			t.Errorf("%s %q: %v, want %v", tc.p.Kind, tc.host, got, tc.want)
		}
	}
}

// The view carries the store's bounded url template map as it is, and omits it when there is none, so the
// unit view and every line without unknown_shape calls stay as they were.
func TestRunModelUsage_UnknownShapeTemplates(t *testing.T) {
	tpl := map[string]int64{"/wardyn/llm/anthropic/deployments/{id}/infer": 3, "other": 1}
	v := buildModelUsageView(store.ModelUsageSummary{Groups: []store.ModelUsageGroup{
		{Vendor: "anthropic", Host: "gw.corp.example", Model: "m", Calls: 4, UncountedCalls: 4,
			UncountedReasons: map[string]int64{"unknown_shape": 4}, UncountedURLTemplates: tpl},
		{Vendor: "openai", Host: "api.openai.com", Model: "gpt-x", Calls: 1},
	}}, 0, nil)
	if got := v.ByModel[0].UncountedURLTemplates; !maps.Equal(got, tpl) {
		t.Errorf("templates = %v, want %v", got, tpl)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "uncounted_url_templates"); n != 1 {
		t.Errorf("uncounted_url_templates appears %d times in %s, want once (the empty map is omitted)", n, b)
	}
}

// A call to an alias host is metered under the alias name; its line names the provider that lists the alias,
// as a call to base_url's host does, and keeps the host it was called on.
func TestRunModelUsage_AliasHostNamesItsProvider(t *testing.T) {
	p := types.ModelProvider{ID: "corp-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example/v1",
		AliasHosts: []string{"gw-alt.corp.example"}}
	v := buildModelUsageView(store.ModelUsageSummary{Groups: []store.ModelUsageGroup{
		{Vendor: "openai", Host: "gw.corp.example", Model: "gpt-x", Calls: 1},
		{Vendor: "openai", Host: "gw-alt.corp.example", Model: "gpt-x", Calls: 1},
	}}, 0, []types.ModelProvider{p})
	if len(v.ByModel) != 2 {
		t.Fatalf("by_model: %+v", v.ByModel)
	}
	for i, host := range []string{"gw.corp.example", "gw-alt.corp.example"} {
		if l := v.ByModel[i]; l.Provider != "corp-gw" || l.Host != host {
			t.Errorf("line %d: provider %q host %q, want corp-gw on %s", i, l.Provider, l.Host, host)
		}
	}
}

// harnessUsageStore is a usageStore that also keeps run harness rows (store.RunHarnessStore).
type harnessUsageStore struct {
	*usageStore
	harnesses map[uuid.UUID][]types.RunHarness
}

func (s *harnessUsageStore) PutRunHarnesses(_ context.Context, runID uuid.UUID, hs []types.RunHarness) error {
	s.harnesses[runID] = hs
	return nil
}

func (s *harnessUsageStore) ListRunHarnesses(_ context.Context, runID uuid.UUID) ([]types.RunHarness, error) {
	return s.harnesses[runID], nil
}

// A run whose second harness was granted a provider of its own: GET model-usage names that provider's base URL
// and alias lines by it, the run's own provider's line by that one, and a host no granted provider serves by the
// host, even when another provider of the site serves it.
func TestRunModelUsage_SecondHarnessProviderNamesItsLines(t *testing.T) {
	us := &usageStore{authzStore: newAuthzStore(), rows: map[uuid.UUID][]egress.ModelUsage{}}
	hs := &harnessUsageStore{usageStore: us, harnesses: map[uuid.UUID][]types.RunHarness{}}
	h := newHarness(t)
	cfg := baseTestConfig(h, hs)
	cfg.OIDC = &oidc.Authenticator{}
	srv := New(cfg)
	us.authzStore.siteCfg = types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{
		{ID: "claude-key", Kind: types.ModelProviderAnthropicAPIKey},
		{ID: "corp-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example/v1", AliasHosts: []string{"gw-alt.corp.example"}},
		{ID: "other-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://other.corp.example/v1"},
	}}}
	id := seedUsageRun(us, "owner-sub", "claude-key")
	us.authzStore.mu.Lock()
	run := us.authzStore.runs[id]
	run.Agent = types.AssistantHarness
	us.authzStore.runs[id] = run
	us.authzStore.mu.Unlock()
	hs.harnesses[id] = []types.RunHarness{
		{Harness: types.AssistantHarness, ModelProviderID: "claude-key", Starts: true},
		{Harness: "codex", ModelProviderID: "corp-gw"},
	}
	for _, host := range []string{"api.anthropic.com", "gw.corp.example", "gw-alt.corp.example", "other.corp.example"} {
		us.rows[id] = append(us.rows[id], egress.ModelUsage{CallID: uuid.New(), Vendor: "openai", Host: host, Model: "m", Input: 1, State: "counted"})
	}
	owner := ssoSession(t, "owner-sub", "owner@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs/"+id.String()+"/model-usage", owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	var v ModelUsageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{"claude-key", "api.anthropic.com"}, {"corp-gw", "gw.corp.example"}, {"corp-gw", "gw-alt.corp.example"},
		{"other.corp.example", "other.corp.example"},
	}
	if len(v.ByModel) != len(want) {
		t.Fatalf("by_model: %+v", v.ByModel)
	}
	for i, wl := range want {
		if l := v.ByModel[i]; l.Provider != wl[0] || l.Host != wl[1] || l.InputTokens != 1 || l.Calls != 1 {
			t.Errorf("line %d: provider %q host %q (%d tokens, %d calls), want %s on %s with one call", i, l.Provider, l.Host,
				l.InputTokens, l.Calls, wl[0], wl[1])
		}
	}
}

// A usage post carries its request path to the store (which keeps it only as a url template on an unknown_shape
// row; the store tests pin that).
func TestIngestModelUsage_PassesTheRequestPath(t *testing.T) {
	srv, us, h := newUsageHarness(t)
	runID := seedUsageRunIn(us, "owner-sub", "", types.RunRunning)
	tok := h.mintRunToken(t, runID)
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "gw.corp.example", State: "uncounted", Reason: "unknown_shape"}
	body := strings.Replace(usageDecisionBody(u, runID), `"path":"/v1/messages"`, `"path":"/t/sk-ant-api03-abc/infer?k=v"`, 1)
	if w := do(t, srv, http.MethodPost, decisionsPath, tok, body); w.Code != http.StatusAccepted {
		t.Fatalf("usage row: %d %s", w.Code, w.Body.String())
	}
	if got := us.paths[u.CallID]; got != "/t/sk-ant-api03-abc/infer?k=v" {
		t.Fatalf("the store was given path %q, want the post's request path", got)
	}
}
