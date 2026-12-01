// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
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

// TestModelPickDispatch: the run's pick is its agent's model in the harness env, the small model alias
// stays, and the run's proxy is handed the provider's whole list for the provider's address. A provider
// with no list hands the proxy nothing.
func TestModelPickDispatch(t *testing.T) {
	endpoint := func(models []types.ProviderModel) types.ModelProvider {
		p := mpKeyProvider("corp-gw", "uid-gw", types.ModelProviderCustomEndpoint,
			types.ProviderHarness{Harness: "claude-code", Path: "/inference", Model: "big-1", FastModel: "small-1"})
		p.BaseURL, p.Models = "https://gw.corp.example", models
		return p
	}
	listed := []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}, {ID: "other-1"}}
	for _, tc := range []struct {
		name, pick, wantModel string
		p                     types.ModelProvider
		wantList              []string
	}{
		{"a pick", "other-1", "other-1", endpoint(listed), []string{"big-1", "small-1", "other-1"}},
		{"no pick", "", "big-1", endpoint(listed), []string{"big-1", "small-1", "other-1"}},
		{"no list", "", "big-1", endpoint(nil), nil},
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
			if env["ANTHROPIC_MODEL"] != tc.wantModel || env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "small-1" {
				t.Errorf("ANTHROPIC_MODEL = %q, ANTHROPIC_DEFAULT_HAIKU_MODEL = %q, want %q and small-1",
					env["ANTHROPIC_MODEL"], env["ANTHROPIC_DEFAULT_HAIKU_MODEL"], tc.wantModel)
			}
			got := plan.providerModels["https://gw.corp.example/inference"]
			if !slices.Equal(got, tc.wantList) || (tc.wantList == nil && plan.providerModels != nil) {
				t.Errorf("provider models = %v, want %v under the provider's address", plan.providerModels, tc.wantList)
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
