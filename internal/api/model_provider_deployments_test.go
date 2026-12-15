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
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider that lists models can map its gateway's deployment ids to listed models and declare
// the gateway's own routes that name one. The rows below pin the write door, that neither is part of the address
// rule, the audit row, and that dispatch, a revive and a move carry them to the proxy.

func deploymentRoute(path string) types.ProviderDeploymentRoute {
	return types.ProviderDeploymentRoute{Path: path, Shape: "openai_chat"}
}

// deploymentRow is a custom endpoint at /inference that lists big-1 and small-1, with the given deployments and
// routes and, when given, path_prefixes.
func deploymentRow(deps []types.ProviderDeployment, routes []types.ProviderDeploymentRoute, prefixes ...string) types.ModelProvider {
	p := endpointProvider()
	p.UID = "uid-deployments"
	p.BaseURL = "https://gateway.corp.example/inference"
	p.Models = []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}}
	for i := range p.Harnesses {
		p.Harnesses[i].Model = "big-1"
	}
	p.PathPrefixes = prefixes
	p.Deployments = deps
	p.DeploymentRoutes = routes
	return p
}

func oneDeployment() []types.ProviderDeployment {
	return []types.ProviderDeployment{{ID: "dep-1", Model: "big-1"}}
}

func TestModelProviders_DeploymentsWriteDoor(t *testing.T) {
	two := append(oneDeployment(), types.ProviderDeployment{ID: "dep-2", Model: "small-1"})
	route := deploymentRoute("/inference/deployments/{id}/infer")
	for _, tc := range []struct {
		name     string
		deps     []types.ProviderDeployment
		routes   []types.ProviderDeploymentRoute
		prefixes []string
		code     int
		field    string
	}{
		{"a deployment and a route", oneDeployment(), []types.ProviderDeploymentRoute{route}, nil, http.StatusOK, ""},
		{"a deployment alone", oneDeployment(), nil, nil, http.StatusOK, ""},
		{"a gateway template with an unprefixed placeholder", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/{id}/infer")}, nil, http.StatusOK, ""},
		{"a model off the list", []types.ProviderDeployment{{ID: "dep-1", Model: "huge-9"}}, nil, nil, http.StatusBadRequest, "deployments"},
		{"an id twice", append(oneDeployment(), oneDeployment()...), nil, nil, http.StatusBadRequest, "deployments"},
		{"an id that is a keyword", []types.ProviderDeployment{{ID: "Deployments", Model: "big-1"}}, nil, nil, http.StatusBadRequest, "deployments"},
		{"a route with no deployment", nil, []types.ProviderDeploymentRoute{route}, nil, http.StatusBadRequest, "deployment_routes"},
		{"a route the gate already reads", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/{id}/chat/completions")}, nil, http.StatusBadRequest, "deployment_routes"},
		{"another deployment named before the placeholder", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/other/{id}/infer")}, nil, http.StatusBadRequest, "deployment_routes"},
		{"two routes that overlap", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/a/{id}/infer"), deploymentRoute("/inference/{id}/b/infer")}, nil, http.StatusBadRequest, "deployment_routes"},
		{"a shape outside the four", oneDeployment(), []types.ProviderDeploymentRoute{{Path: route.Path, Shape: "bedrock_invoke"}}, nil, http.StatusBadRequest, "deployment_routes"},
		{"a route off base_url", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/elsewhere/{id}/infer")}, nil, http.StatusBadRequest, "deployment_routes"},
		{"a prefix that names a stand-in id", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/deployments/{id}/infer")}, []string{"/deployments/x"}, http.StatusBadRequest, "deployment_routes"},
		{"a prefix that covers the one id", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/deployments/{id}/infer")}, []string{"/deployments/dep-1"}, http.StatusOK, ""},
		{"a second id the prefix does not cover", two, []types.ProviderDeploymentRoute{deploymentRoute("/deployments/{id}/infer")}, []string{"/deployments/dep-1"}, http.StatusBadRequest, "deployment_routes"},
		{"an id that only starts with the prefix", []types.ProviderDeployment{{ID: "dep-10", Model: "big-1"}}, []types.ProviderDeploymentRoute{deploymentRoute("/deployments/{id}/infer")}, []string{"/deployments/dep-1"}, http.StatusBadRequest, "deployment_routes"},
		{"a prefix that covers every id", two, []types.ProviderDeploymentRoute{deploymentRoute("/deployments/{id}/infer")}, []string{"/deployments"}, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSiteConfigStore{}
			srv, _ := newSiteConfigHarness(t, fake)
			raw, _ := json.Marshal(providerBlock(deploymentRow(tc.deps, tc.routes, tc.prefixes...)))
			w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw))
			if w.Code != tc.code {
				t.Fatalf("PUT = %d %s, want %d", w.Code, w.Body, tc.code)
			}
			if tc.code == http.StatusOK {
				got := fake.putSeen.ModelProviders.Providers[0]
				if !slices.Equal(got.Deployments, tc.deps) || !slices.Equal(got.DeploymentRoutes, tc.routes) {
					t.Errorf("stored deployments %+v routes %+v", got.Deployments, got.DeploymentRoutes)
				}
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reason != reasonModelProviderDeploymentInvalid || body.Field != tc.field {
				t.Errorf("reason=%q field=%q, want %q and %q", body.Reason, body.Field, reasonModelProviderDeploymentInvalid, tc.field)
			}
			if fake.putSeen != nil {
				t.Error("a refused block was stored")
			}
		})
	}
}

// A provider kind that takes no deployments is refused for them, and a run-time-only field is no address change.
func TestModelProviders_DeploymentsKindAndCredentials(t *testing.T) {
	notEndpoint := keyProvider("corp", "claude-code")
	notEndpoint.UID = "uid-corp"
	notEndpoint.Models = []types.ProviderModel{{ID: "big-1"}}
	notEndpoint.Harnesses[0].Model = "big-1"
	notEndpoint.Deployments = oneDeployment()
	fake := &fakeSiteConfigStore{}
	srv, _ := newSiteConfigHarness(t, fake)
	raw, _ := json.Marshal(providerBlock(notEndpoint))
	if w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonModelProviderDeploymentInvalid) {
		t.Errorf("an API key provider with deployments: PUT = %d %s", w.Code, w.Body)
	}

	base := deploymentRow(nil, nil)
	for name, next := range map[string]types.ModelProvider{
		"deployments added": deploymentRow(oneDeployment(), nil),
		"route added":       deploymentRow(oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/{id}/infer")}),
		"deployment edited": deploymentRow([]types.ProviderDeployment{{ID: "dep-1", Model: "small-1"}}, nil),
	} {
		if providerAddressChanged(base, next) || providerAddressDigest(base) != providerAddressDigest(next) {
			t.Errorf("%s: the address changed", name)
		}
		if slices.Contains(invalidatedProviderUIDs(providerBlock(base), providerBlock(next)), base.UID) {
			t.Errorf("%s: the provider's credentials were invalidated", name)
		}
	}
}

// The model_provider.write row carries counts, and which provider changed, and never an id or a route.
func TestModelProviders_DeploymentsAudit(t *testing.T) {
	fake := &fakeSiteConfigStore{}
	srv, audit := newSiteConfigHarness(t, fake)
	row := deploymentRow(oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/{id}/infer")})
	raw, _ := json.Marshal(providerBlock(row))
	if w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw)); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	datum, _ := json.Marshal(modelProviderWriteDatum(t, audit))
	for _, want := range []string{`"deployments":{"corp-gateway":1}`, `"deployment_routes":{"corp-gateway":1}`, `"deployments_changed":["corp-gateway"]`} {
		if !strings.Contains(string(datum), want) {
			t.Errorf("model_provider.write lacks %s: %s", want, datum)
		}
	}
	for _, leak := range []string{"dep-1", "big-1", "/deployments/", "{id}"} {
		if strings.Contains(string(datum), leak) {
			t.Errorf("model_provider.write carries %q: %s", leak, datum)
		}
	}
}

// Dispatch hands the run's proxy each key lane's deployments and routes under the lane's address, with the provider's
// name, and the config it builds loads. A provider that maps none leaves the map nil, and its name alone needs no
// runner setting.
func TestDispatch_DeploymentsReachProxyConfig(t *testing.T) {
	const addr = "https://gw.corp.example:443"
	route := types.ProviderDeploymentRoute{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}
	for _, mapped := range []bool{true, false} {
		p := types.ModelProvider{ID: "gw", UID: "uid-gw", Name: "Corp gateway", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example/inference",
			Models:    []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}},
			Harnesses: []types.ProviderHarness{{Harness: types.AssistantHarness, Path: "/anthropic", Model: "big-1"}}}
		if mapped {
			p.Deployments = oneDeployment()
			p.DeploymentRoutes = []types.ProviderDeploymentRoute{route}
		}
		st := &bearerGuardStore{
			run:  types.AgentRun{ID: uuid.New(), Agent: types.AssistantHarness, CreatedBy: mpOwner, ModelProviderID: p.ID},
			site: types.SiteConfig{ModelProviders: providerBlock(p)},
		}
		h, sec := bearerGuardHarness(t, st)
		if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey)); err != nil {
			t.Fatal(err)
		}
		rows := harnessRows{{Harness: types.AssistantHarness, ModelProviderID: p.ID, Starts: true}}
		plan, _, _, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
		if !ok {
			t.Fatal("dispatch refused the run")
		}
		if mapped {
			if got := plan.providerNames[addr]; got != "Corp gateway" {
				t.Errorf("provider names = %v, want Corp gateway under %s", plan.providerNames, addr)
			}
		} else if plan.providerNames != nil {
			t.Errorf("a provider that maps no deployment sent names %v: a proxy from before provider_names refuses the key", plan.providerNames)
		}
		if !mapped {
			pc := runner.ProxyConfig{ProviderDeployments: plan.providerDeployments, ProviderNames: plan.providerNames}
			if plan.providerDeployments != nil || len(runnerwire.ProxySettingsSet(pc)) != 0 {
				t.Fatalf("a provider that maps none: plan %v, settings %v", plan.providerDeployments, runnerwire.ProxySettingsSet(pc))
			}
			continue
		}
		want := runner.ProviderDeployments{Map: map[string]string{"dep-1": "big-1"}, Routes: []runner.DeploymentRoute{{Path: route.Path, Shape: route.Shape}}}
		if got, has := plan.providerDeployments[addr]; len(plan.providerDeployments) != 1 || !has || got.Map["dep-1"] != "big-1" || !slices.Equal(got.Routes, want.Routes) {
			t.Fatalf("provider deployments = %v, want %v under %s", plan.providerDeployments, want, addr)
		}
		pc := runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080", LLMUpstreams: plan.llmUpstreams,
			ProviderModels: plan.providerModels, ProviderDeployments: plan.providerDeployments, ProviderNames: plan.providerNames}
		if got := runnerwire.ProxySettingsSet(pc); !slices.Contains(got, runnerwire.ProxySettingProviderDeployments) {
			t.Errorf("settings set = %v, want provider_deployments", got)
		}
		raw, err := runner.BuildProxyConfig(st.run.ID, pc, runner.ProxyListenPort)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := proxy.LoadConfigBytes(raw); err != nil {
			t.Fatalf("the dispatched config does not load: %v", err)
		}
	}
}

// Only a lane that goes to an upstream is named: a lane on a vendor's own host adds no name, so a refusal there never
// labels the vendor's host as a provider.
func TestDispatch_ProviderNamesOnlyForUpstreamLanes(t *testing.T) {
	gw := types.ModelProvider{ID: "gw", UID: "uid-gw", Name: "Corp gateway", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example/inference",
		Models: []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}}, Deployments: oneDeployment(),
		DeploymentRoutes: []types.ProviderDeploymentRoute{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}},
		Harnesses:        []types.ProviderHarness{{Harness: "claude-code", Path: "/anthropic", Model: "big-1"}}}
	vendor := mpKeyProvider("openai", "uid-openai", types.ModelProviderOpenAIAPIKey, types.ProviderHarness{Harness: laneSecondHarness, Model: "gpt-test"})
	vendor.Name = "OpenAI"
	st := &bearerGuardStore{
		run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: gw.ID},
		site: types.SiteConfig{ModelProviders: providerBlock(gw, vendor)},
	}
	h, sec := bearerGuardHarness(t, st)
	for _, uid := range []string{gw.UID, vendor.UID} {
		if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(uid, providerKeyPart), []byte(mpOwnerKey)); err != nil {
			t.Fatal(err)
		}
	}
	rows := harnessRows{{Harness: "claude-code", ModelProviderID: gw.ID, Starts: true}, {Harness: laneSecondHarness, ModelProviderID: vendor.ID}}
	plan, _, _, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
	if !ok {
		t.Fatal("dispatch refused the run")
	}
	if want := map[string]string{"https://gw.corp.example:443": "Corp gateway"}; !mapsEqual(plan.providerNames, want) {
		t.Fatalf("provider names = %v, want only the upstream lane %v", plan.providerNames, want)
	}
}

// Two providers that put credentials on one gateway host never reach the proxy's maps: dispatch refuses the run
// (laneConflict, the create door's own test) before either lane's deployments or name are recorded, so one address
// never holds two providers' maps. One provider on two harnesses is one lane's address and one map.
func TestDispatch_DeploymentsOnOneGatewayHost(t *testing.T) {
	endpoint := func(id, uid string) types.ModelProvider {
		return types.ModelProvider{ID: id, UID: uid, Name: id, Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example",
			Models: []types.ProviderModel{{ID: "big-1"}, {ID: "small-1"}}, Deployments: oneDeployment(),
			DeploymentRoutes: []types.ProviderDeploymentRoute{{Path: "/deployments/{id}/infer", Shape: "openai_chat"}},
			Harnesses:        []types.ProviderHarness{{Harness: "claude-code", Path: "/anthropic", Model: "big-1"}, {Harness: laneSecondHarness, Path: "/openai", Model: "big-1"}}}
	}
	for _, tc := range []struct{ name, second string }{{"two providers", "gw-2"}, {"one provider on two harnesses", "gw"}} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := endpoint("gw", "uid-gw"), endpoint(tc.second, "uid-"+tc.second)
			providers := []types.ModelProvider{first}
			if second.ID != first.ID {
				providers = append(providers, second)
			}
			st := &bearerGuardStore{
				run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: first.ID},
				site: types.SiteConfig{ModelProviders: providerBlock(providers...)},
			}
			h, sec := bearerGuardHarness(t, st)
			for _, p := range providers {
				if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey)); err != nil {
					t.Fatal(err)
				}
			}
			rows := harnessRows{{Harness: "claude-code", ModelProviderID: first.ID, Starts: true}, {Harness: laneSecondHarness, ModelProviderID: second.ID}}
			plan, _, _, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
			if tc.second != "gw" {
				if ok || plan.providerDeployments != nil || plan.providerNames != nil || !strings.Contains(auditDatums(h, "run.create"), "gw-2") {
					t.Fatalf("ok=%v deployments=%v names=%v, want the run refused naming gw-2 with nothing recorded", ok, plan.providerDeployments, plan.providerNames)
				}
				return
			}
			if !ok || len(plan.providerDeployments) != 1 || len(plan.providerNames) != 1 {
				t.Fatalf("ok=%v deployments=%v names=%v, want one map and one name for the one address", ok, plan.providerDeployments, plan.providerNames)
			}
		})
	}
}

// No two providers of one run reach the proxy's maps under one origin: laneConflict compares the bare host, so a
// second provider is refused whatever its port or scheme, with its own model list or not. One provider on two harnesses
// shares one origin and one set of data.
func TestProviderModelKeyOneOriginOneProvider(t *testing.T) {
	endpoint := func(id, base string, models ...string) types.ModelProvider {
		p := types.ModelProvider{ID: id, UID: "uid-" + id, Name: id, Kind: types.ModelProviderCustomEndpoint, BaseURL: base,
			Harnesses: []types.ProviderHarness{{Harness: "claude-code", Path: "/anthropic"}, {Harness: "codex-cli", Path: "/openai"}}}
		for _, m := range models {
			p.Models = append(p.Models, types.ProviderModel{ID: m})
		}
		return p
	}
	lanesOf := func(t *testing.T, a, b types.ModelProvider) ([]types.RunHarness, []providerLane) {
		pairs := []types.RunHarness{{Harness: "claude-code", ModelProviderID: a.ID}, {Harness: "codex-cli", ModelProviderID: b.ID}}
		lanes := make([]providerLane, len(pairs))
		for i, p := range []types.ModelProvider{a, b} {
			k, ok := providerKeyLaneFor(p, pairs[i].Harness)
			if !ok {
				t.Fatalf("no key lane for %s on %s", p.ID, pairs[i].Harness)
			}
			lanes[i].chosen, lanes[i].key = &chosenProvider{provider: p}, k
		}
		return pairs, lanes
	}
	first := endpoint("gw-a", "https://gw.corp.example", "big-1")
	for _, base := range []string{"https://gw.corp.example", "https://gw.corp.example:8443", "http://gw.corp.example", "https://GW.corp.example/other"} {
		t.Run(base, func(t *testing.T) {
			pairs, lanes := lanesOf(t, first, endpoint("gw-b", base, "small-1"))
			if j, host := laneConflict(pairs, lanes); j != 1 || host != "gw.corp.example" {
				t.Errorf("laneConflict = (%d, %q), want the second provider refused on gw.corp.example", j, host)
			}
		})
	}
	t.Run("one provider on two harnesses", func(t *testing.T) {
		pairs, lanes := lanesOf(t, first, first) // the same provider on both harnesses
		if j, _ := laneConflict(pairs, lanes); j != 0 {
			t.Errorf("laneConflict refused one provider on two harnesses at lane %d", j)
		}
		if a, b := providerModelKey(lanes[0].key), providerModelKey(lanes[1].key); a != b || a != "https://gw.corp.example:443" {
			t.Errorf("keys = %q, %q, want one shared origin", a, b)
		}
	})
}

// A revive and a restart build the run's new proxy from its stored config, and the map, routes and names come back.
func TestDeploymentsSurviveTheStoredConfig(t *testing.T) {
	const addr = "https://gw.corp.example:443"
	cfg := proxy.Config{
		ProviderDeployments: map[string]proxy.ProviderDeploymentsConfig{addr: {
			Map:    map[string]string{"dep-1": "big-1"},
			Routes: []proxy.DeploymentRouteConfig{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}},
		}},
		ProviderNames: map[string]string{addr: "Corp gateway"},
	}
	spec := localStoredSpec(cfg)
	got := spec.ProxyConfig.ProviderDeployments[addr]
	if got.Map["dep-1"] != "big-1" || len(got.Routes) != 1 || got.Routes[0].Path != "/inference/deployments/{id}/infer" || got.Routes[0].Shape != "openai_chat" {
		t.Errorf("stored spec deployments = %+v", spec.ProxyConfig.ProviderDeployments)
	}
	if spec.ProxyConfig.ProviderNames[addr] != "Corp gateway" {
		t.Errorf("stored spec names = %v", spec.ProxyConfig.ProviderNames)
	}
	// The names ride only with deployments, however the config is rebuilt: the same stored names without them are
	// dropped by the config written for the proxy, and kept with them.
	for _, withDeployments := range []bool{true, false} {
		c := cfg
		if !withDeployments {
			c.ProviderDeployments = nil
		}
		raw, err := runner.BuildProxyConfig(uuid.New(), localStoredSpec(c).ProxyConfig, runner.ProxyListenPort)
		if err != nil {
			t.Fatal(err)
		}
		if has := strings.Contains(string(raw), `"provider_names"`); has != withDeployments {
			t.Errorf("deployments=%v: rebuilt config has provider_names = %v:\n%s", withDeployments, has, raw)
		}
	}
	if spec := localStoredSpec(proxy.Config{}); spec.ProxyConfig.ProviderDeployments != nil {
		t.Errorf("a config with none restored %v", spec.ProxyConfig.ProviderDeployments)
	}
}

// A move to a runner that does not carry the provider_deployments setting names it; one that carries it, a run that
// maps none, and a run that only names its provider are not refused.
func TestMissingProxySetting_ProviderDeployments(t *testing.T) {
	const addr = "https://gw.corp.example:443"
	pc := runner.ProxyConfig{ProviderDeployments: map[string]runner.ProviderDeployments{addr: {Map: map[string]string{"dep-1": "big-1"}}}}
	if got := missingProxySetting(pc, runnerwire.Caps{MoveState: true}); got != runnerwire.ProxySettingProviderDeployments {
		t.Errorf("a runner without the setting: missing %q, want provider_deployments", got)
	}
	if got := missingProxySetting(pc, runnerwire.Caps{MoveState: true, ProxySettings: runnerwire.ProxySettings}); got != "" {
		t.Errorf("a runner carrying it: missing %q", got)
	}
	if got := missingProxySetting(runner.ProxyConfig{}, runnerwire.Caps{MoveState: true}); got != "" {
		t.Errorf("no deployments: missing %q", got)
	}
	if got := missingProxySetting(runner.ProxyConfig{ProviderNames: map[string]string{addr: "Corp gateway"}}, runnerwire.Caps{MoveState: true}); got != "" {
		t.Errorf("a provider name alone: missing %q", got)
	}
}

// Both doors that save model providers refuse a bad deployment or route with the same reason and field, and write
// nothing; a good one is stored through each.
func TestDeploymentsRefusedAtBothDoors(t *testing.T) {
	route := deploymentRoute("/inference/deployments/{id}/infer")
	for _, door := range extraHeaderPutRoutes {
		for _, tc := range []struct {
			name   string
			deps   []types.ProviderDeployment
			routes []types.ProviderDeploymentRoute
			field  string // "" is accepted
		}{
			{"a deployment and a route", oneDeployment(), []types.ProviderDeploymentRoute{route}, ""},
			{"a model off the list", []types.ProviderDeployment{{ID: "dep-1", Model: "huge-9"}}, nil, "deployments"},
			{"a route with no deployment", nil, []types.ProviderDeploymentRoute{route}, "deployment_routes"},
			{"another deployment named before the placeholder", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/other/{id}/infer")}, "deployment_routes"},
			{"a route the gate already reads", oneDeployment(), []types.ProviderDeploymentRoute{deploymentRoute("/inference/deployments/{id}/chat/completions")}, "deployment_routes"},
		} {
			t.Run(door.path+" "+tc.name, func(t *testing.T) {
				fake := &fakeSiteConfigStore{}
				w := do(t, putServer(t, fake), http.MethodPut, door.path, adminToken, door.body(t, providerBlock(deploymentRow(tc.deps, tc.routes))))
				if tc.field == "" {
					if w.Code != http.StatusOK || fake.putSeen == nil || len(fake.putSeen.ModelProviders.Providers[0].Deployments) != len(tc.deps) {
						t.Fatalf("PUT = %d %s, want it stored", w.Code, w.Body)
					}
					return
				}
				var body errorBody
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusBadRequest || body.Reason != reasonModelProviderDeploymentInvalid || body.Field != tc.field {
					t.Errorf("PUT = %d reason=%q field=%q, want 400 %q and %q", w.Code, body.Reason, body.Field, reasonModelProviderDeploymentInvalid, tc.field)
				}
				if fake.putSeen != nil {
					t.Error("a refused block was written")
				}
			})
		}
	}
}

// A run that maps deployments needs a runner whose wardyn-runnerd carries provider_deployments, at create and at
// the revive of its stored config; an older runner is refused with the proxy-setting reason before anything is sent
// or claimed, a capable one is not, and a run that only names its provider is not refused by either.
func TestProviderDeploymentsNeedARunnerThatCarriesTheSetting(t *testing.T) {
	const addr = "https://gw.corp.example:443"
	mapped := runner.ProxyConfig{ProviderDeployments: map[string]runner.ProviderDeployments{addr: {
		Map: map[string]string{"dep-1": "big-1"}, Routes: []runner.DeploymentRoute{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}}}}}
	namedOnly := runner.ProxyConfig{ProviderNames: map[string]string{addr: "Corp gateway"}}

	connect := func(t *testing.T, caps runnerwire.Caps) (*remote.Substrate, *callCountingTransport) {
		t.Helper()
		caps.Version = "test"
		caps.Support = substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}} // a create is judged on the runner's class first
		data, err := json.Marshal(caps)
		if err != nil {
			t.Fatal(err)
		}
		tr := &callCountingTransport{}
		sub := remote.New(uuid.NewString(), tr, remote.Options{})
		sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
		return sub, tr
	}

	// Create.
	sub, tr := connect(t, capsNaming(runnerwire.ProxySettingProviderDeployments))
	_, err := sub.CreateSandbox(context.Background(), runner.SandboxSpec{ProxyConfig: mapped})
	if hint, reason := sandboxCreateFailure(err); reason != reasonRunnerProxySetting || !strings.Contains(hint, "too old for provider_deployments") || tr.calls.Load() != 0 {
		t.Fatalf("create on an older runner = %v (reason %q, hint %q, %d calls), want %s naming provider_deployments and no call", err, reason, hint, tr.calls.Load(), reasonRunnerProxySetting)
	}
	if _, err = sub.CreateSandbox(context.Background(), runner.SandboxSpec{ProxyConfig: namedOnly}); tr.calls.Load() == 0 {
		t.Errorf("a create that only names its provider = %v, want it to reach the older runner", err)
	}
	sub, tr = connect(t, capsNaming())
	if _, err = sub.CreateSandbox(context.Background(), runner.SandboxSpec{ProxyConfig: mapped}); tr.calls.Load() == 0 {
		t.Errorf("a create on a capable runner = %v, want it to reach the runner", err)
	}

	// Revive: the stored config's deployments reach the check through runner.ProxySettingsOf.
	cfg := proxy.Config{ProviderDeployments: map[string]proxy.ProviderDeploymentsConfig{addr: {
		Map: map[string]string{"dep-1": "big-1"}, Routes: []proxy.DeploymentRouteConfig{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}}}}}
	pc := runner.ProxySettingsOf(cfg)
	if len(pc.ProviderDeployments[addr].Map) != 1 {
		t.Fatalf("the stored config's deployments did not reach the proxy config the revive checks: %+v", pc.ProviderDeployments)
	}
	rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingProviderDeployments), true, pc)
	if rerr == nil || rerr.reason != reasonRunnerProxySetting || !strings.Contains(rerr.msg, "too old for provider_deployments") {
		t.Fatalf("revive refusal = %+v, want %s naming provider_deployments", rerr, reasonRunnerProxySetting)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(), true, pc); rerr != nil {
		t.Errorf("a runner naming the setting was refused: %+v", rerr)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingProviderDeployments), false, pc); rerr != nil {
		t.Errorf("a runner not connected was refused here: %+v", rerr)
	}
	named := runner.ProxySettingsOf(proxy.Config{ProviderNames: map[string]string{addr: "Corp gateway"}})
	if rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingProviderDeployments), true, named); rerr != nil {
		t.Errorf("a stored config that only names its provider was refused: %+v", rerr)
	}
}
