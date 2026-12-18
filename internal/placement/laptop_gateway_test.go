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

const laptopGatewayBase = "https://GW.corp.example/anthropic"

// laptopGatewayPlan is a run whose provider an admin allowed on a person's managed runner, as dispatch writes it:
// the gateway's address under the vendor host, its extra headers keyed by the lower-cased host, and the marker.
func laptopGatewayPlan(owner types.RunnerOwnerKind, trust types.RunnerTrustClass) LocalPlan {
	return LocalPlan{OwnerKind: owner, Trust: trust, Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{
		LLMUpstreams:      map[string]string{"api.anthropic.com": laptopGatewayBase},
		LLMHeaders:        map[string]map[string]string{"gw.corp.example": {"X-Team": "platform"}},
		LLMLaptopGateways: []string{laptopGatewayBase},
	}}}
}

func TestLaptopGatewayAdmittedOnManagedPersonRunner(t *testing.T) {
	out, r := LocalEligibility(laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice))
	if r != nil {
		t.Fatalf("refused: %+v", r)
	}
	if out.ProxyConfig.LLMUpstreams["api.anthropic.com"] != laptopGatewayBase || len(out.ProxyConfig.LLMHeaders) != 1 {
		t.Fatalf("laptop copy lost the gateway: %+v", out.ProxyConfig)
	}
}

func TestLaptopGatewayRefusedOnPersonalRunner(t *testing.T) {
	_, r := LocalEligibility(laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustPersonal))
	if r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LLMUpstreams" {
		t.Fatalf("refusal %+v, want placement_credential on ProxyConfig.LLMUpstreams", r)
	}
	s := r.Sentence()
	if !strings.Contains(s, "company-managed device") || strings.Contains(s, "allow_person_credential_on_laptop_runners") ||
		strings.Count(s, "remote-hosted runner") != 2 {
		t.Errorf("sentence %q, want only the managed-device remedy and no repeated remote-hosted clause", s)
	}
}

// A base no admin flagged is told to ask for the provider to be allowed, and never also to mark the runner.
func TestLaptopGatewayUnflaggedBaseOnPersonalRunner(t *testing.T) {
	p := laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustPersonal)
	p.Spec.ProxyConfig.LLMLaptopGateways = nil
	_, r := LocalEligibility(p)
	if r == nil || r.Field != "ProxyConfig.LLMUpstreams" {
		t.Fatalf("refusal %+v, want one on ProxyConfig.LLMUpstreams", r)
	}
	s := r.Sentence()
	if !strings.Contains(s, "allow_person_credential_on_laptop_runners") || strings.Contains(s, "company-managed") ||
		strings.Count(s, "remote-hosted runner") != 2 {
		t.Errorf("sentence %q, want only the allow-the-provider remedy and no repeated remote-hosted clause", s)
	}
}

func TestLaptopGatewayRefusedOnOrgRunner(t *testing.T) {
	for _, trust := range []types.RunnerTrustClass{types.RunnerTrustManagedDevice, types.RunnerTrustOrgCluster, ""} {
		_, r := LocalEligibility(laptopGatewayPlan(types.RunnerOwnerOrg, trust))
		if r == nil || r.Field != "ProxyConfig.LLMUpstreams" {
			t.Errorf("trust %q: refusal %+v, want one on ProxyConfig.LLMUpstreams", trust, r)
			continue
		}
		if strings.Contains(r.Sentence(), "allow_person_credential_on_laptop_runners") || strings.Contains(r.Sentence(), "company-managed") {
			t.Errorf("trust %q: sentence %q offers a person's runner remedy on an organisation's runner", trust, r.Sentence())
		}
	}
}

// A person's managed runner that is refused for an unflagged gateway says how an admin can allow it.
func TestLaptopGatewayUnflaggedBaseRefused(t *testing.T) {
	p := laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice)
	p.Spec.ProxyConfig.LLMUpstreams["api.openai.com"] = "https://other.corp.example/v1"
	_, r := LocalEligibility(p)
	if r == nil || r.Field != "ProxyConfig.LLMUpstreams" {
		t.Fatalf("refusal %+v, want one on ProxyConfig.LLMUpstreams", r)
	}
	s := r.Sentence()
	if !strings.Contains(s, "(api.openai.com)") || strings.Contains(s, "api.anthropic.com") || !strings.Contains(s, "allow_person_credential_on_laptop_runners") ||
		strings.Contains(s, "company-managed") || strings.Count(s, "remote-hosted runner") != 2 {
		t.Errorf("sentence %q, want it to name only api.openai.com and the flag, with no managed-device remedy", s)
	}
}

func TestLaptopGatewayHeadersAdmittedForItsHostOnly(t *testing.T) {
	p := laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice)
	p.Spec.ProxyConfig.LLMHeaders["other.corp.example"] = map[string]string{"X-Team": "platform"}
	if _, r := LocalEligibility(p); r == nil || r.Field != "ProxyConfig.LLMHeaders" {
		t.Fatalf("refusal %+v, want one on ProxyConfig.LLMHeaders for a host no flagged gateway has", r)
	}
	// Headers with no flagged gateway behind them stay refused on the same runner.
	p = laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice)
	p.Spec.ProxyConfig.LLMLaptopGateways = nil
	p.Spec.ProxyConfig.LLMUpstreams = nil
	if _, r := LocalEligibility(p); r == nil || r.Field != "ProxyConfig.LLMHeaders" {
		t.Fatalf("refusal %+v, want one on ProxyConfig.LLMHeaders with no flagged gateway", r)
	}
}

func TestLaptopGatewayGatewayIdentityStillRefuses(t *testing.T) {
	p := laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice)
	p.Spec.ProxyConfig.GatewayIdentity = []proxy.GatewayIdentityRoute{{ProviderID: "corp-gw"}}
	_, r := LocalEligibility(p)
	if r == nil || r.Field != "ProxyConfig.GatewayIdentity" {
		t.Fatalf("refusal %+v, want one on ProxyConfig.GatewayIdentity", r)
	}
}
