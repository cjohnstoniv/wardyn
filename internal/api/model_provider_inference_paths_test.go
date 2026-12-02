// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A provider with a base_url can list inference_paths: model routes the run proxy's meter reads. The rows
// below pin the write door, that the list is no part of the address rule, and that dispatch, a revive and a
// move carry it to the proxy.

func inferenceRow(paths ...types.ProviderInferencePath) types.ModelProvider {
	p := endpointProvider()
	p.UID = "uid-inference"
	p.BaseURL = "https://gateway.corp.example/inference"
	p.InferencePaths = paths
	return p
}

func declaredRoute(path string) types.ProviderInferencePath {
	return types.ProviderInferencePath{Path: path, Shape: "anthropic_messages"}
}

func TestModelProviders_InferencePathsRefusedWithReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		paths  []types.ProviderInferencePath
		code   int
		reason string
	}{
		{"one path", []types.ProviderInferencePath{declaredRoute("/inference/deployments/{deployment}/infer")}, http.StatusOK, ""},
		{"a trailing slash is normalised", []types.ProviderInferencePath{declaredRoute("/inference/deployments/{deployment}/infer/")}, http.StatusOK, ""},
		{"a placeholder last", []types.ProviderInferencePath{declaredRoute("/inference/{x}")}, http.StatusBadRequest, reasonModelProviderInferencePathInvalid},
		{"traversal", []types.ProviderInferencePath{declaredRoute("/a/../b")}, http.StatusBadRequest, reasonModelProviderInferencePathInvalid},
		{"a shape outside the four", []types.ProviderInferencePath{{Path: "/a/infer", Shape: "bedrock_invoke"}}, http.StatusBadRequest, reasonModelProviderInferencePathInvalid},
		{"two that overlap", []types.ProviderInferencePath{declaredRoute("/a/{x}/infer"), declaredRoute("/a/b/infer")}, http.StatusBadRequest, reasonModelProviderInferencePathInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSiteConfigStore{}
			srv, _ := newSiteConfigHarness(t, fake)
			raw, _ := json.Marshal(providerBlock(inferenceRow(tc.paths...)))
			w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw))
			if w.Code != tc.code {
				t.Fatalf("PUT = %d %s, want %d", w.Code, w.Body, tc.code)
			}
			if tc.code == http.StatusOK {
				got := fake.putSeen.ModelProviders.Providers[0].InferencePaths
				if len(got) != 1 || got[0].Path != "/inference/deployments/{deployment}/infer" || got[0].Shape != "anthropic_messages" {
					t.Errorf("stored inference_paths = %+v", got)
				}
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reason != tc.reason || body.Field != "inference_paths" {
				t.Errorf("reason=%q field=%q, want %q and inference_paths", body.Reason, body.Field, tc.reason)
			}
			if fake.putSeen != nil {
				t.Error("a refused block was stored")
			}
		})
	}
}

// inference_paths change only what is counted, so editing them is no address change: nobody's stored
// credential is removed.
func TestModelProviders_InferencePathsChangeKeepsCredentials(t *testing.T) {
	base := inferenceRow()
	for name, next := range map[string]types.ModelProvider{
		"added":   inferenceRow(declaredRoute("/a/infer")),
		"changed": inferenceRow(declaredRoute("/b/infer")),
	} {
		if providerAddressChanged(base, next) || providerAddressDigest(base) != providerAddressDigest(next) {
			t.Errorf("%s: the address changed", name)
		}
		if slices.Contains(invalidatedProviderUIDs(providerBlock(base), providerBlock(next)), base.UID) {
			t.Errorf("%s: the provider's credentials were invalidated", name)
		}
	}
}

// Dispatch hands the run's proxy each key lane's declared routes under the lane's address, and the config it
// builds loads. A provider that declares none leaves the field nil.
func TestDispatch_InferencePathsReachProxyConfig(t *testing.T) {
	for _, declared := range []bool{true, false} {
		p := types.ModelProvider{ID: "gw", UID: "uid-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example",
			Harnesses: []types.ProviderHarness{{Harness: types.AssistantHarness, Path: "/anthropic", Model: "big-1"}}}
		if declared {
			p.InferencePaths = []types.ProviderInferencePath{declaredRoute("/inference/deployments/{deployment}/infer")}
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
		if !declared {
			pc := runner.ProxyConfig{InferencePaths: plan.inferencePaths}
			if plan.inferencePaths != nil || len(runnerwire.ProxySettingsSet(pc)) != 0 {
				t.Fatalf("a provider with no paths: plan %v, settings %v", plan.inferencePaths, runnerwire.ProxySettingsSet(pc))
			}
			continue
		}
		want := []types.ProviderInferencePath{declaredRoute("/inference/deployments/{deployment}/infer")}
		if got := plan.inferencePaths["https://gw.corp.example:443"]; len(plan.inferencePaths) != 1 || !slices.Equal(got, want) {
			t.Fatalf("inference paths = %v, want %v under https://gw.corp.example:443", plan.inferencePaths, want)
		}
		raw, err := runner.BuildProxyConfig(st.run.ID, runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080",
			LLMUpstreams: plan.llmUpstreams, InferencePaths: plan.inferencePaths}, runner.ProxyListenPort)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := proxy.LoadConfigBytes(raw); err != nil {
			t.Fatalf("the dispatched config does not load: %v", err)
		}
	}
}

// A revive and a restart build the run's new proxy from its stored config, and the declared routes come back.
func TestInferencePathsSurviveTheStoredConfig(t *testing.T) {
	want := map[string][]types.ProviderInferencePath{"https://gw.corp.example:443": {declaredRoute("/a/{x}/infer")}}
	spec := localStoredSpec(proxy.Config{InferencePaths: want})
	if got := spec.ProxyConfig.InferencePaths["https://gw.corp.example:443"]; !slices.Equal(got, want["https://gw.corp.example:443"]) {
		t.Errorf("stored spec inference paths = %v, want %v", spec.ProxyConfig.InferencePaths, want)
	}
}

// A move to a runner that does not carry the inference_paths setting names it; one that carries it, or a run
// with no declared route, is not refused.
func TestMissingProxySetting_InferencePaths(t *testing.T) {
	pc := runner.ProxyConfig{InferencePaths: map[string][]types.ProviderInferencePath{"https://gw.corp.example:443": {declaredRoute("/a/infer")}}}
	if got := missingProxySetting(pc, runnerwire.Caps{MoveState: true}); got != runnerwire.ProxySettingInferencePaths {
		t.Errorf("a runner without the setting: missing %q, want inference_paths", got)
	}
	if got := missingProxySetting(pc, runnerwire.Caps{MoveState: true, ProxySettings: runnerwire.ProxySettings}); got != "" {
		t.Errorf("a runner carrying it: missing %q", got)
	}
	if got := missingProxySetting(runner.ProxyConfig{}, runnerwire.Caps{MoveState: true}); got != "" {
		t.Errorf("no declared route: missing %q", got)
	}
}

// A subscription provider that routes through its own gateway declares routes like a key lane does: dispatch hands
// them to the run's proxy under the gateway's scheme, host and port, the generated config loads, and a runner
// that does not carry the setting is refused for it. A subscription on the vendor host declares none.
func TestDispatch_SubscriptionInferencePathsReachProxyConfig(t *testing.T) {
	p := subProvider("sub-gw")
	p.BaseURL = "https://llm.corp.example:8443/anthropic"
	p.InferencePaths = []types.ProviderInferencePath{declaredRoute("/anthropic/deployments/{deployment}/infer")}
	h, st, _ := subHarness(t, p)
	plan, ok := dispatchSub(h, st, &types.RunPolicySpec{}, map[string]string{}, nil)
	if !ok {
		t.Fatal("dispatch refused the run")
	}
	key := "https://llm.corp.example:8443"
	if got := plan.inferencePaths[key]; len(plan.inferencePaths) != 1 || !slices.Equal(got, p.InferencePaths) {
		t.Fatalf("inference paths = %v, want %v under %s", plan.inferencePaths, p.InferencePaths, key)
	}
	pc := runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080", LLMUpstreams: plan.llmUpstreams,
		LLMChannelHosts: plan.channelHosts, InferencePaths: plan.inferencePaths}
	raw, err := runner.BuildProxyConfig(st.run.ID, pc, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.LoadConfigBytes(raw); err != nil {
		t.Fatalf("the dispatched config does not load: %v", err)
	}
	if got := missingProxySetting(pc, runnerwire.Caps{MoveState: true}); got != runnerwire.ProxySettingInferencePaths {
		t.Errorf("an old runner: missing %q, want inference_paths", got)
	}

	vendor := subProvider("sub-vendor")
	h, st, _ = subHarness(t, vendor)
	plan, ok = dispatchSub(h, st, &types.RunPolicySpec{}, map[string]string{}, nil)
	if !ok || plan.inferencePaths != nil {
		t.Fatalf("a subscription on the vendor host: ok=%v paths=%v, want none", ok, plan.inferencePaths)
	}
}
