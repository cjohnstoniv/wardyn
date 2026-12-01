// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// listedKeyProvider is an Anthropic key provider for claude-code that lists two models, big-1 the default.
func listedKeyProvider() types.ModelProvider {
	p := keyProvider("corp", "claude-code")
	p.UID = "uid-corp"
	p.Harnesses[0].Model = "big-1"
	p.Models = []types.ProviderModel{{ID: "big-1", ContextWindow: 200000}, {ID: "small-1"}}
	return p
}

// TestModelPickAtCreate: a listed pick is kept on the run, no pick keeps none, and a pick the provider does
// not list, or any pick on a provider with no list, is refused 422 model_not_listed with no run.
func TestModelPickAtCreate(t *testing.T) {
	noList := keyProvider("corp", "claude-code")
	noList.UID = "uid-corp"
	for _, tc := range []struct {
		name, body string
		p          types.ModelProvider
		want       int
		stored     string
	}{
		{"a listed pick", `{"agent":"claude-code","task":"t","model":"small-1"}`, listedKeyProvider(), http.StatusCreated, "small-1"},
		{"a padded listed pick", `{"agent":"claude-code","task":"t","model":" big-1 "}`, listedKeyProvider(), http.StatusCreated, "big-1"},
		{"no pick", `{"agent":"claude-code","task":"t"}`, listedKeyProvider(), http.StatusCreated, ""},
		{"a pick not listed", `{"agent":"claude-code","task":"t","model":"gpt-4o"}`, listedKeyProvider(), http.StatusUnprocessableEntity, ""},
		{"a pick on a provider with no list", `{"agent":"claude-code","task":"t","model":"big-1"}`, noList, http.StatusUnprocessableEntity, ""},
		{"no pick on a provider with no list", `{"agent":"claude-code","task":"t"}`, noList, http.StatusCreated, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := providerRunFixture(t, types.SiteConfig{ModelProviders: providerBlock(tc.p)}, &capStore{}, nil)
			if err := srv.cfg.Secrets.For("sub-pick").Put(context.Background(), providerSecretName(tc.p.UID, providerKeyPart), []byte("sk-ant-own-key")); err != nil {
				t.Fatal(err)
			}
			w := do(t, srv, http.MethodPost, "/api/v1/runs", providerAdminToken(srv, "sub-pick"), tc.body)
			if w.Code != tc.want {
				t.Fatalf("create = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			st := srv.cfg.Store.(*integStore)
			if tc.want != http.StatusCreated {
				if got := errorReasonOf(w.Body.String()); got != reasonModelNotListed {
					t.Errorf("reason = %q, want %q", got, reasonModelNotListed)
				}
				st.mu.Lock()
				n := len(st.runs)
				st.mu.Unlock()
				if n != 0 {
					t.Errorf("a refused pick stored %d run(s)", n)
				}
				return
			}
			var got types.AgentRun
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			st.mu.Lock()
			stored := st.runs[got.ID].Model
			st.mu.Unlock()
			if got.Model != tc.stored || stored != tc.stored {
				t.Errorf("run.model = %q, stored %q, want %q", got.Model, stored, tc.stored)
			}
		})
	}
}

// TestModelPickRefusalSentences names the provider and the model, and says what to do.
func TestModelPickRefusalSentences(t *testing.T) {
	p := listedKeyProvider()
	if msg := modelPickRefusal("", p, true); msg != "" {
		t.Errorf("no pick: %q", msg)
	}
	if msg := modelPickRefusal("big-1", p, true); msg != "" {
		t.Errorf("a listed pick: %q", msg)
	}
	if msg := modelPickRefusal("gpt-4o", p, true); !strings.Contains(msg, `"gpt-4o"`) || !strings.Contains(msg, "corp") {
		t.Errorf("not listed: %q", msg)
	}
	if msg := modelPickRefusal("x", keyProvider("plain", "claude-code"), true); !strings.Contains(msg, "lists no models") {
		t.Errorf("no list: %q", msg)
	}
	if msg := modelPickRefusal("x", types.ModelProvider{}, false); msg != modelPickNoProviderMsg {
		t.Errorf("no provider: %q", msg)
	}
	if msg := modelPickRefusal(strings.Repeat("m", 300), p, true); strings.Contains(msg, strings.Repeat("m", 101)) {
		t.Errorf("a long pick is repeated whole: %d bytes", len(msg))
	}
}

// TestProviderModelsWriteValidation: the provider write refuses a list its harness default is not on,
// and a list on a kind that cannot carry one; an empty list is stored as none.
func TestProviderModelsWriteValidation(t *testing.T) {
	ok := listedKeyProvider()
	if _, err := validateModelProviders(providerBlock(ok), providerWriteEnv{}); err != nil {
		t.Fatalf("a valid list: %v", err)
	}
	off := listedKeyProvider()
	off.Harnesses[0].Model = "gpt-4o"
	if _, err := validateModelProviders(providerBlock(off), providerWriteEnv{}); err == nil ||
		!strings.Contains(err.Error(), `model_providers: "corp": claude-code: model "gpt-4o" is not on models`) {
		t.Errorf("default not listed: %v", err)
	}
	bedrock := ssoProvider()
	bedrock.Models = []types.ProviderModel{{ID: bedrock.Harnesses[0].Model}}
	if _, err := validateModelProviders(providerBlock(bedrock), providerWriteEnv{}); err == nil || !strings.Contains(err.Error(), "models applies only to") {
		t.Errorf("a list on a Bedrock provider: %v", err)
	}
	empty := keyProvider("corp", "claude-code")
	empty.Models = []types.ProviderModel{}
	if got := normalizeModelProviders(providerBlock(empty)); got.Providers[0].Models != nil {
		t.Errorf("an empty list is stored as %v, want none", got.Providers[0].Models)
	}
	padded := listedKeyProvider()
	padded.Models[0].ID = " big-1 "
	if got := normalizeModelProviders(providerBlock(padded)); got.Providers[0].Models[0].ID != "big-1" {
		t.Errorf("a padded id is stored as %q", got.Providers[0].Models[0].ID)
	}
}

// TestModelPickDispatch: the run's pick is its agent's model in the harness env, and with a list every
// Claude Code tier alias is that model, the haiku tier fast_model's when set, so no background call asks
// for a model the proxy refuses. The run's proxy is handed the provider's whole list for the provider's
// host and port. A provider with no list hands the proxy nothing and pins no tier.
func TestModelPickDispatch(t *testing.T) {
	endpoint := func(fast string, models []types.ProviderModel) types.ModelProvider {
		p := mpKeyProvider("corp-gw", "uid-gw", types.ModelProviderCustomEndpoint,
			types.ProviderHarness{Harness: "claude-code", Path: "/inference", Model: "big-1", FastModel: fast})
		p.BaseURL, p.Models = "https://gw.corp.example", models
		return p
	}
	listed := []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}, {ID: "other-1"}}
	all := []string{"big-1", "small-1", "other-1"}
	for _, tc := range []struct {
		name, pick, key        string
		p                      types.ModelProvider
		model, top, mid, small string
		wantList               []string
	}{
		{"a pick", "other-1", "https://gw.corp.example:443", endpoint("small-1", listed), "other-1", "other-1", "other-1", "small-1", all},
		{"no pick", "", "https://gw.corp.example:443", endpoint("small-1", listed), "big-1", "big-1", "big-1", "small-1", all},
		{"no fast model", "other-1", "https://gw.corp.example:443", endpoint("", listed), "other-1", "other-1", "other-1", "other-1", all},
		{"an API key provider", "small-1", "https://api.anthropic.com:443", listedKeyProvider(), "small-1", "small-1", "small-1", "small-1", []string{"big-1", "small-1"}},
		{"no list", "", "https://gw.corp.example:443", endpoint("small-1", nil), "big-1", "", "", "small-1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &bearerGuardStore{
				run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: tc.p.ID, Model: tc.pick},
				site: types.SiteConfig{ModelProviders: providerBlock(tc.p)},
			}
			h := mpHarness(t, st, tc.p)
			policy := types.RunPolicySpec{}
			plan, env, _, ok := mpDispatch(t, h, st, &policy, nil)
			if !ok {
				t.Fatal("dispatch refused the run")
			}
			got := []string{env["ANTHROPIC_MODEL"], env["ANTHROPIC_DEFAULT_OPUS_MODEL"], env["ANTHROPIC_DEFAULT_SONNET_MODEL"], env["ANTHROPIC_DEFAULT_HAIKU_MODEL"]}
			if want := []string{tc.model, tc.top, tc.mid, tc.small}; !slices.Equal(got, want) {
				t.Errorf("model and the three tier models = %q, want %q", got, want)
			}
			if !slices.Equal(plan.providerModels[tc.key], tc.wantList) || (tc.wantList == nil && plan.providerModels != nil) {
				t.Errorf("provider models = %v, want %v under %s", plan.providerModels, tc.wantList, tc.key)
			}
		})
	}
}

// TestModelPickIsTheOwnAgentsAlone: another harness of the run, on its own lane, keeps its own model.
func TestModelPickIsTheOwnAgentsAlone(t *testing.T) {
	run := types.AgentRun{Agent: "claude-code", ModelProviderID: "corp", Model: "small-1"}
	if got := laneRun(run, types.RunHarness{Harness: "claude-code", ModelProviderID: "corp"}); got.Model != "small-1" {
		t.Errorf("the run's own lane lost its pick: %q", got.Model)
	}
	if got := laneRun(run, types.RunHarness{Harness: "codex-cli", ModelProviderID: "corp"}); got.Model != "" {
		t.Errorf("another harness got the pick: %q", got.Model)
	}
}

// TestModelPickSurvivesTheStoredConfig: a revive and a restart build the run's new proxy from its stored
// config, and the provider list comes back from it; the pick itself is in the sandbox's env, which a
// revive keeps.
func TestModelPickSurvivesTheStoredConfig(t *testing.T) {
	want := map[string][]string{"https://gw.corp.example/inference": {"big-1", "small-1"}}
	spec := localStoredSpec(proxy.Config{ProviderModels: want})
	if got := spec.ProxyConfig.ProviderModels["https://gw.corp.example/inference"]; !slices.Equal(got, want["https://gw.corp.example/inference"]) {
		t.Errorf("stored spec provider models = %v, want %v", spec.ProxyConfig.ProviderModels, want)
	}
}

// TestSetupProviderModels: a member's provider row carries the list and each served harness's default.
func TestSetupProviderModels(t *testing.T) {
	models, defaults := setupProviderModels(listedKeyProvider(), []string{"claude-code"})
	if len(models) != 2 || models[0].ContextWindow != 200000 || defaults["claude-code"] != "big-1" {
		t.Errorf("models = %+v defaults = %v", models, defaults)
	}
	if models, defaults := setupProviderModels(keyProvider("plain", "claude-code"), []string{"claude-code"}); models != nil || defaults != nil {
		t.Errorf("no list: models = %v defaults = %v", models, defaults)
	}
}

// TestModelPickDispatchRechecksTheList: dispatch checks the run's stored pick against the provider it
// builds the env and the proxy's list from, so a pick the provider stopped listing after create is
// refused model_not_listed before any credential is authored. A run that made no pick is not.
func TestModelPickDispatchRechecksTheList(t *testing.T) {
	endpoint := func(models []types.ProviderModel) types.ModelProvider {
		p := mpKeyProvider("corp-gw", "uid-gw", types.ModelProviderCustomEndpoint,
			types.ProviderHarness{Harness: "claude-code", Path: "/inference", Model: "big-1"})
		p.BaseURL, p.Models = "https://gw.corp.example", models
		return p
	}
	for _, tc := range []struct {
		name, pick string
		models     []types.ProviderModel
		ok         bool
	}{
		{"still listed", "other-1", []types.ProviderModel{{ID: "big-1"}, {ID: "other-1"}}, true},
		{"the whole list removed", "other-1", nil, false},
		{"its id removed", "other-1", []types.ProviderModel{{ID: "big-1"}}, false},
		{"no pick, list removed", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := endpoint(tc.models)
			st := &bearerGuardStore{
				run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: p.ID, Model: tc.pick},
				site: types.SiteConfig{ModelProviders: providerBlock(p)},
			}
			h := mpHarness(t, st, p)
			rows := harnessRows{{Harness: "claude-code", ModelProviderID: p.ID, Starts: true}}
			_, env, grants, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
			if ok != tc.ok {
				t.Fatalf("dispatch ok = %v, want %v", ok, tc.ok)
			}
			if tc.ok {
				if want := cmp.Or(tc.pick, "big-1"); env["ANTHROPIC_MODEL"] != want {
					t.Errorf("ANTHROPIC_MODEL = %q, want %q", env["ANTHROPIC_MODEL"], want)
				}
				return
			}
			if len(grants) != 0 {
				t.Errorf("a refused pick authored %d grant(s)", len(grants))
			}
			if rows := auditDatums(h, "run.create"); !strings.Contains(rows, reasonModelNotListed) || !strings.Contains(rows, `\"other-1\"`) {
				t.Errorf("the refusal's run.create row does not name the reason and the pick: %s", rows)
			}
		})
	}
}

// TestProviderModelsTwoHarnessPathsLoad: one provider serving two harnesses on two paths of its host
// hands the proxy one list for that host and port, and the config dispatch builds loads.
func TestProviderModelsTwoHarnessPathsLoad(t *testing.T) {
	p := types.ModelProvider{ID: "gw", UID: "uid-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example",
		Harnesses: []types.ProviderHarness{{Harness: "claude-code", Path: "/anthropic", Model: "big-1"}, {Harness: laneSecondHarness, Path: "/openai", Model: "gpt-1"}},
		Models:    []types.ProviderModel{{ID: "big-1"}, {ID: "gpt-1"}}}
	st := &bearerGuardStore{
		run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: p.ID},
		site: types.SiteConfig{ModelProviders: providerBlock(p)},
	}
	h, sec := bearerGuardHarness(t, st)
	if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey)); err != nil {
		t.Fatal(err)
	}
	rows := harnessRows{{Harness: "claude-code", ModelProviderID: p.ID, Starts: true}, {Harness: laneSecondHarness, ModelProviderID: p.ID}}
	plan, _, _, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
	if !ok {
		t.Fatal("dispatch refused the run")
	}
	want := map[string][]string{"https://gw.corp.example:443": {"big-1", "gpt-1"}}
	if len(plan.providerModels) != 1 || !slices.Equal(plan.providerModels["https://gw.corp.example:443"], want["https://gw.corp.example:443"]) {
		t.Fatalf("provider models = %v, want %v", plan.providerModels, want)
	}
	raw, err := runner.BuildProxyConfig(st.run.ID, runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080",
		LLMUpstreams: plan.llmUpstreams, ProviderModels: plan.providerModels}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.LoadConfigBytes(raw); err != nil {
		t.Fatalf("the dispatched config does not load: %v", err)
	}
}

// TestProviderModelKey: one entry per scheme, host and port; a path never splits it, a port does.
func TestProviderModelKey(t *testing.T) {
	for in, want := range map[string]string{
		"https://GW.corp.example/anthropic": "https://gw.corp.example:443",
		"https://gw.corp.example:443/x":     "https://gw.corp.example:443",
		"https://gw.corp.example:8443/x":    "https://gw.corp.example:8443",
		"http://10.0.0.5:11434/v1":          "http://10.0.0.5:11434",
		"http://[fd00::1]/v1":               "http://[fd00::1]:80",
	} {
		if got := providerModelKey(providerKeyLane{upstream: in}); got != want {
			t.Errorf("%s: key = %q, want %q", in, got, want)
		}
	}
	if got := providerModelKey(providerKeyLane{vendorHost: "api.anthropic.com"}); got != "https://api.anthropic.com:443" {
		t.Errorf("vendor host: key = %q", got)
	}
}

// TestProviderModelsAuditFacets: model_provider.write says how many models each provider lists and whose
// list the write changed, and says nothing of either when no provider lists any.
func TestProviderModelsAuditFacets(t *testing.T) {
	plain := keyProvider("corp", "claude-code")
	plain.UID = "uid-corp"
	none := modelProviderAuditData(types.ModelProviders{}, types.ModelProviders{Providers: []types.ModelProvider{plain}})
	if _, named := none["models"]; named {
		t.Error("a write with no list names models")
	}
	if _, named := none["models_changed"]; named {
		t.Error("a write with no list names models_changed")
	}
	data := modelProviderAuditData(types.ModelProviders{Providers: []types.ModelProvider{plain}},
		types.ModelProviders{Providers: []types.ModelProvider{listedKeyProvider()}})
	if got, _ := data["models"].(map[string]int); got["corp"] != 2 || len(got) != 1 {
		t.Errorf("models = %#v, want {corp: 2}", data["models"])
	}
	if got, _ := data["models_changed"].([]string); !slices.Equal(got, []string{"corp"}) {
		t.Errorf("models_changed = %#v, want [corp]", data["models_changed"])
	}
	same := modelProviderAuditData(types.ModelProviders{Providers: []types.ModelProvider{listedKeyProvider()}},
		types.ModelProviders{Providers: []types.ModelProvider{listedKeyProvider()}})
	if _, named := same["models_changed"]; named {
		t.Error("an unchanged list is named as changed")
	}
}
