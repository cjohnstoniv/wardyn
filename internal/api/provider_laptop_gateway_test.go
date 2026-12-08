// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// laptopGatewayProvider is a custom_endpoint provider an admin allowed on a person's managed runner.
func laptopGatewayProvider() types.ModelProvider {
	p := mpKeyProvider("corp", "uid-lg", types.ModelProviderCustomEndpoint, types.ProviderHarness{Harness: "claude-code", Path: "/anthropic"})
	p.BaseURL = "https://gw.corp.example"
	p.Auth = &types.ProviderAuth{Header: "api-key", Format: "%s"}
	p.AllowPersonCredentialOnLaptopRunners = true
	return p
}

// The flag is for a key or custom_endpoint provider that has a base_url and sends no run identity.
func TestProviderLaptopGatewayValidation(t *testing.T) {
	with := func(p types.ModelProvider, edit func(*types.ModelProvider)) *types.ModelProviders {
		edit(&p)
		return providerBlock(p)
	}
	for _, tc := range []struct {
		name  string
		block *types.ModelProviders
		want  string
	}{
		{"a custom endpoint with a base_url", with(laptopGatewayProvider(), func(*types.ModelProvider) {}), ""},
		{"a key kind routed through a gateway", with(keyProvider("a", "claude-code"), func(p *types.ModelProvider) {
			p.BaseURL, p.AllowPersonCredentialOnLaptopRunners = "https://llm.corp.example/anthropic", true
		}), ""},
		{"the flag off on a key kind with no base_url", with(keyProvider("a", "claude-code"), func(*types.ModelProvider) {}), ""},
		{"a local_model", with(localModelProvider(), func(p *types.ModelProvider) { p.AllowPersonCredentialOnLaptopRunners = true }),
			"allow_person_credential_on_laptop_runners is for anthropic_api_key"},
		{"no base_url", with(keyProvider("a", "claude-code"), func(p *types.ModelProvider) { p.AllowPersonCredentialOnLaptopRunners = true }),
			"allow_person_credential_on_laptop_runners needs a base_url"},
		{"a gateway_identity", with(laptopGatewayProvider(), func(p *types.ModelProvider) {
			p.GatewayIdentity = &types.ModelProviderGatewayIdentity{Audience: "gw-aud"}
		}), "cannot be set with gateway_identity"},
		{"a Bedrock kind", with(ssoProvider(), func(p *types.ModelProvider) { p.AllowPersonCredentialOnLaptopRunners = true }),
			"allow_person_credential_on_laptop_runners is for anthropic_api_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateModelProviders(normalizeModelProviders(tc.block), providerWriteEnv{})
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused a valid block: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("accepted a block it must refuse (want %q)", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("refusal = %q, want it to carry %q", err, tc.want)
			}
		})
	}
}

// Create marks a flagged provider's address for the person's own key, and not for a service owner whose provider
// has a service grant, nor with the flag off, nor for a local model.
func TestLocalPlanMarksFlaggedGateway(t *testing.T) {
	service := types.ServicePrincipalPrefix + "ci"
	granted := laptopGatewayProvider()
	granted.OIDC = &types.ProviderOIDC{ServiceGrant: &types.ProviderServiceGrant{GrantType: types.ServiceGrantTypeClientCreds}}
	off := laptopGatewayProvider()
	off.AllowPersonCredentialOnLaptopRunners = false
	local := localModelProvider()
	local.AllowPersonCredentialOnLaptopRunners = true
	for _, tc := range []struct {
		name  string
		p     types.ModelProvider
		owner string
		mark  bool
	}{
		{"a person's own key", laptopGatewayProvider(), "alice", true},
		{"a service owner whose provider has no service grant", laptopGatewayProvider(), service, true},
		{"a service owner whose provider has a service grant", granted, service, false},
		{"a person on a provider with a service grant", granted, "alice", true},
		{"the flag off", off, "alice", false},
		{"a local model", local, "alice", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, ok := providerKeyLaneFor(tc.p, "claude-code")
			if !ok || l.upstream == "" {
				t.Fatalf("lane ok=%v upstream=%q, want a gateway lane", ok, l.upstream)
			}
			l.owner = tc.owner
			var lanes providerDispatch
			lanes.addLaptopGateway(l)
			lanes.addLaptopGateway(l) // once
			want := []string(nil)
			if tc.mark {
				want = []string{l.upstream}
			}
			if !slices.Equal(lanes.laptopGateways, want) {
				t.Errorf("laptopGateways = %v, want %v", lanes.laptopGateways, want)
			}
		})
	}
}

// Dispatch sets the marker beside LLMUpstreams for a flagged provider and writes none for an unflagged one.
func TestDispatchMarksFlaggedGateway(t *testing.T) {
	for _, flagged := range []bool{true, false} {
		p := laptopGatewayProvider()
		p.AllowPersonCredentialOnLaptopRunners = flagged
		st := &bearerGuardStore{
			run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: p.ID},
			site: types.SiteConfig{ModelProviders: providerBlock(p)},
		}
		h := mpHarness(t, st, p)
		plan, _, _, ok := mpDispatch(t, h, st, &types.RunPolicySpec{}, nil)
		if !ok {
			t.Fatalf("flagged=%v: dispatch refused", flagged)
		}
		base := plan.llmUpstreams["api.anthropic.com"]
		want := []string(nil)
		if flagged {
			want = []string{base}
		}
		if base == "" || !slices.Equal(plan.llmLaptopGateways, want) {
			t.Errorf("flagged=%v: llmLaptopGateways = %v with upstream %q, want %v", flagged, plan.llmLaptopGateways, base, want)
		}
	}
}

// A revived run is judged by the marker its first dispatch stored.
func TestLocalStoredSpecKeepsLaptopGateways(t *testing.T) {
	cfg := proxy.Config{LLMLaptopGateways: []string{"https://gw.corp.example/anthropic"}}
	if got := localStoredSpec(cfg).ProxyConfig.LLMLaptopGateways; !slices.Equal(got, cfg.LLMLaptopGateways) {
		t.Fatalf("a revived run's stored spec holds %v, want %v", got, cfg.LLMLaptopGateways)
	}
}

// The organisation-side engine of a run on a person's runner holds no gateway table, headers or marker.
func TestViaOrgClearsLaptopGateways(t *testing.T) {
	srv, ls, _, run := localDispatchFixture(t, types.PlacementLocal)
	ctx := context.Background()
	spec := localOrgNetworkSpec(run.ID)
	spec.ProxyConfig.ControlPlaneURL = "http://127.0.0.1:9"
	if !srv.classifyLocalDispatch(ctx, run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), types.SiteConfig{}, &spec, nil, llmTransport{}, false) {
		t.Fatal("an all-own plan was refused")
	}
	raw, err := srv.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	const base = "https://gw.corp.example/anthropic"
	stored["llm_upstreams"] = map[string]string{"api.anthropic.com": base}
	stored["llm_headers"] = map[string]any{"gw.corp.example": map[string]string{"X-Team": "platform"}}
	stored["llm_laptop_gateways"] = []string{base}
	if err := srv.storeRunProxyConfig(ctx, run.ID, mustJSON(stored)); err != nil {
		t.Fatal(err)
	}
	sc := types.SiteConfig{}
	srv.cfg.Store = siteConfigDispatchStore{localDispatchStore: ls, sc: &sc}
	cfg, err := srv.viaOrgEngineConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.LLMLaptopGateways) != 0 || len(cfg.LLMUpstreams) != 0 || len(cfg.LLMHeaders) != 0 {
		t.Errorf("the organisation-side engine kept %v, %v, %v; want none", cfg.LLMLaptopGateways, cfg.LLMUpstreams, cfg.LLMHeaders)
	}
}
