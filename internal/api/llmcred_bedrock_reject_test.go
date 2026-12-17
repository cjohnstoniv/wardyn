// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// siteOnlyStore answers the one read denyAlwaysReject makes: the site config.
type siteOnlyStore struct {
	unsupportedRunStore
	sc types.SiteConfig
}

func (s siteOnlyStore) GetSiteConfig(context.Context) (types.SiteConfig, error) { return s.sc, nil }

// TestDenyAlwaysReject_BedrockLaneIsGuarded: denyAlwaysReject — the guard
// whose whole job is to refuse a deny·always that permanently breaks a
// workspace's model access — must count a Bedrock provider's hosts as model
// hosts: its bearer lane TLS-MITMs bedrock-runtime and injects the
// Authorization header proxy-side, which is exactly the "proxy-side credential
// injection refuses a denied host" failure the guard's own message names. The
// hosts come from the provider row only; the boot Bedrock region is retired.
//
// The anthropic row is here so a fix that simply refused everything could not
// pass, and the unrelated row so the guard still lets ordinary hosts through.
func TestDenyAlwaysReject_BedrockLaneIsGuarded(t *testing.T) {
	bedrock := func(baseURL string) types.SiteConfig {
		return types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
			ID: "bedrock", UID: "uid-bedrock", Kind: types.ModelProviderBedrockBearer,
			Bedrock:   &types.BedrockSettings{Region: "us-east-1", BaseURL: baseURL},
			Harnesses: []types.ProviderHarness{{Harness: "claude-code", Model: "us.anthropic.claude-x"}},
		}}}}
	}
	for _, tc := range []struct {
		name    string
		sc      types.SiteConfig
		host    string
		refused bool
	}{
		{"anthropic (already guarded)", types.SiteConfig{}, "api.anthropic.com", true},
		{"bedrock data plane", bedrock(""), "bedrock-runtime.us-east-1.amazonaws.com", true},
		{"bedrock control plane", bedrock(""), "bedrock.us-east-1.amazonaws.com", true},
		{"bedrock data plane, trailing dot + case", bedrock(""), "Bedrock-Runtime.US-East-1.amazonaws.com.", true},
		{
			"provider bedrock.base_url override host",
			bedrock("https://vpce-abc.bedrock-runtime.us-east-1.vpce.amazonaws.com"),
			"vpce-abc.bedrock-runtime.us-east-1.vpce.amazonaws.com", true,
		},
		{"an ordinary app host stays decidable", bedrock(""), "api.example.com", false},
		{"bedrock host with no Bedrock provider stays decidable", types.SiteConfig{}, "bedrock-runtime.us-east-1.amazonaws.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{Store: siteOnlyStore{sc: tc.sc}}}
			why, err := s.denyAlwaysReject(context.Background(), types.Workspace{}, tc.host)
			if err != nil {
				t.Fatalf("denyAlwaysReject(%q): %v", tc.host, err)
			}
			if refused := why != ""; refused != tc.refused {
				t.Fatalf("denyAlwaysReject(%q) = %q (refused=%v), want refused=%v", tc.host, why, refused, tc.refused)
			}
			if tc.refused && !strings.Contains(why, "permanently break model access") {
				t.Errorf("refusal for %q did not come from the model-provider arm: %q", tc.host, why)
			}
		})
	}
}

// failingSiteStore is a store whose site config read fails.
type failingSiteStore struct{ unsupportedRunStore }

func (failingSiteStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, errors.New("site config unavailable")
}

// TestDenyAlwaysReject_SiteConfigErrorIsNotADecision: a site config that cannot be read
// must surface as an error, not as "no model hosts", so no permanent deny is written
// on it; once the read recovers the Bedrock host is refused and an ordinary host decidable.
func TestDenyAlwaysReject_SiteConfigErrorIsNotADecision(t *testing.T) {
	const bedrockHost = "bedrock-runtime.us-east-1.amazonaws.com"
	failing := &Server{cfg: Config{Store: failingSiteStore{}}}
	for _, host := range []string{bedrockHost, "api.example.com"} {
		if why, err := failing.denyAlwaysReject(context.Background(), types.Workspace{}, host); err == nil {
			t.Fatalf("denyAlwaysReject(%q) with a failing site config read = %q, nil; want an error", host, why)
		}
	}
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
		ID: "bedrock", UID: "uid-bedrock", Kind: types.ModelProviderBedrockBearer,
		Bedrock:   &types.BedrockSettings{Region: "us-east-1"},
		Harnesses: []types.ProviderHarness{{Harness: "claude-code", Model: "us.anthropic.claude-x"}},
	}}}}
	ok := &Server{cfg: Config{Store: siteOnlyStore{sc: sc}}}
	if why, err := ok.denyAlwaysReject(context.Background(), types.Workspace{}, bedrockHost); err != nil || why == "" {
		t.Errorf("recovered read: bedrock host = %q, %v; want a refusal", why, err)
	}
	if why, err := ok.denyAlwaysReject(context.Background(), types.Workspace{}, "api.example.com"); err != nil || why != "" {
		t.Errorf("recovered read: ordinary host = %q, %v; want decidable", why, err)
	}
}

// TestApproveAlwaysRejects_StaysAsOnMainForBedrockHosts: the model-provider row
// hosts join the record-promotion skip set only. approve·always on a Bedrock
// host is accepted exactly as before (a wider refusal is a posture change).
func TestApproveAlwaysRejects_StaysAsOnMainForBedrockHosts(t *testing.T) {
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
		ID: "bedrock", UID: "uid-bedrock", Kind: types.ModelProviderBedrockBearer,
		Bedrock:   &types.BedrockSettings{Region: "us-east-1"},
		Harnesses: []types.ProviderHarness{{Harness: "claude-code", Model: "us.anthropic.claude-x"}},
	}}}}
	s := &Server{cfg: Config{Store: siteOnlyStore{sc: sc}}}
	const host = "bedrock-runtime.us-east-1.amazonaws.com"
	if _, refused := s.approveAlwaysRejects(context.Background(), types.Workspace{})[host]; refused {
		t.Errorf("approve·always on %s is refused; it must behave as on main", host)
	}
	providerHosts, err := s.modelProviderRowHostSet(context.Background())
	if err != nil {
		t.Fatalf("modelProviderRowHostSet: %v", err)
	}
	if _, skipped := s.recordPromoteSkipHosts(context.Background(), types.Workspace{}, providerHosts)[host]; !skipped {
		t.Errorf("record promotion does not skip %s", host)
	}
}
