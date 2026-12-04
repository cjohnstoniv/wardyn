// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run that carries identity routes is refused by the gateway identity gate, which names the server or
// provider, even when an earlier gate's field is set too; without routes the earlier gate answers.
func TestLocalEligibility_GatewayIdentityNamedOverEarlierGates(t *testing.T) {
	upstreams := map[string]string{"api.openai.com": "https://gw.corp.example/v1"}
	headers := map[string]map[string]string{"gw.corp.example": {"X-Team": "platform"}}
	provider := []proxy.GatewayIdentityRoute{{Host: "gw.corp.example", Port: 443, ProviderID: "corp-gw", Audience: "a"}}
	mcp := []proxy.GatewayIdentityRoute{{Host: "corp-mcp.corp.example", Port: 443, MCPKey: "corp-mcp", Audience: "corp-mcp"}}
	for _, tc := range []struct {
		name      string
		cfg       runner.ProxyConfig
		wantField string
		wantName  string
	}{
		{"upstreams with a provider route", runner.ProxyConfig{LLMUpstreams: upstreams, GatewayIdentity: provider}, "ProxyConfig.GatewayIdentity", "corp-gw"},
		{"upstreams and headers with a provider route", runner.ProxyConfig{LLMUpstreams: upstreams, LLMHeaders: headers, GatewayIdentity: provider}, "ProxyConfig.GatewayIdentity", "corp-gw"},
		{"upstreams with an MCP-only route", runner.ProxyConfig{LLMUpstreams: upstreams, GatewayIdentity: mcp}, "ProxyConfig.GatewayIdentity", "corp-mcp"},
		{"upstreams alone", runner.ProxyConfig{LLMUpstreams: upstreams}, "ProxyConfig.LLMUpstreams", ""},
		{"headers alone", runner.ProxyConfig{LLMHeaders: headers}, "ProxyConfig.LLMHeaders", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := LocalEligibility(LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: tc.cfg}})
			if r == nil || r.Field != tc.wantField {
				t.Fatalf("refusal %v, want a refusal on %s", r, tc.wantField)
			}
			if tc.wantName != "" && !strings.Contains(r.Sentence(), tc.wantName) {
				t.Fatalf("sentence %q does not name %q", r.Sentence(), tc.wantName)
			}
		})
	}
}

// A gateway that sends no identity (a key or custom-endpoint provider with a base URL) is refused on the
// same reason with a sentence that names the vendor host and where the run can go, and never the gateway's
// address or the internal rule text.
func TestLocalEligibility_GatewayRefusalIsPlain(t *testing.T) {
	cfg := runner.ProxyConfig{
		LLMUpstreams: map[string]string{"api.anthropic.com": "https://gw.corp.example/v1", "api.openai.com": "https://gw.corp.example/v1"},
		LLMHeaders:   map[string]map[string]string{"gw.corp.example": {"X-Team": "platform"}},
	}
	_, r := LocalEligibility(LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: cfg}})
	if r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LLMUpstreams" {
		t.Fatalf("refusal %v, want placement_credential on ProxyConfig.LLMUpstreams", r)
	}
	for _, want := range []string{"api.anthropic.com, api.openai.com", "own gateway", "remote-hosted runner", "ask an administrator"} {
		if !strings.Contains(r.Sentence(), want) {
			t.Errorf("sentence %q lacks %q", r.Sentence(), want)
		}
	}
	for _, bad := range []string{"gw.corp.example", "credential variant", "ProxyConfig"} {
		if strings.Contains(r.Sentence(), bad) {
			t.Errorf("sentence %q carries %q", r.Sentence(), bad)
		}
	}
	// Headers alone take the same sentence without naming a host.
	cfg.LLMUpstreams = nil
	_, r = LocalEligibility(LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: cfg}})
	if r == nil || r.Field != "ProxyConfig.LLMHeaders" || !strings.Contains(r.Sentence(), "remote-hosted runner") || strings.Contains(r.Sentence(), "gw.corp.example") {
		t.Fatalf("headers refusal %v", r)
	}
}

// The gateway sentence names the kind of runner it was judged for, and a local model server's names the flag
// that admits it only where the flag can: a person's own runner.
func TestLocalEligibility_GatewayRefusalByRunnerAndModel(t *testing.T) {
	gw := runner.ProxyConfig{LLMUpstreams: map[string]string{"api.anthropic.com": "https://gw.corp.example/v1"}}
	for owner, want := range map[types.RunnerOwnerKind]string{
		types.RunnerOwnerPerson: "a person's own runner",
		types.RunnerOwnerOrg:    "a self-hosted runner",
		"":                      "a runner of this kind",
	} {
		_, r := LocalEligibility(LocalPlan{OwnerKind: owner, Spec: runner.SandboxSpec{ProxyConfig: gw}})
		if r == nil || !strings.Contains(r.Sentence(), "not sent to "+want+",") || strings.Contains(r.Sentence(), "allow_on_laptop_runners") {
			t.Errorf("owner %q: sentence %v, want a gateway sentence for %q", owner, r, want)
		}
	}
	for _, tc := range []struct {
		owner types.RunnerOwnerKind
		flag  bool
		want  string
		flagd bool
	}{
		{types.RunnerOwnerPerson, false, "a person's own runner", true},
		{types.RunnerOwnerOrg, false, "a self-hosted runner", false},
		{types.RunnerOwnerOrg, true, "a self-hosted runner", false},
	} {
		_, r := LocalEligibility(laptopModelPlan(tc.flag, tc.owner))
		if r == nil || !strings.Contains(r.Sentence(), "local model server") || strings.Contains(r.Sentence(), "own gateway") ||
			!strings.Contains(r.Sentence(), "not sent to "+tc.want+".") || strings.Contains(r.Sentence(), "allow_on_laptop_runners") != tc.flagd {
			t.Errorf("owner %q flag %v: sentence %v", tc.owner, tc.flag, r)
		}
	}
}
