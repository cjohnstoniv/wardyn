// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A gateway header whose value the organisation holds is refused on every person's runner, even a managed one whose
// gateway an admin allowed there: root on that machine could read the value from its runner.
func TestLocalEligibilityRefusesSecretGatewayHeaders(t *testing.T) {
	secret := []proxy.InjectionConfig{{GrantID: uuid.New(), InjectionRule: egress.InjectionRule{
		Host: "gw.corp.example", Header: "X-Upstream-Key", Format: "%s", RequireTLS: true}}}
	for _, trust := range []types.RunnerTrustClass{types.RunnerTrustManagedDevice, types.RunnerTrustPersonal} {
		p := LocalPlan{OwnerKind: types.RunnerOwnerPerson, Trust: trust}
		p.Spec.ProxyConfig.LLMSecretHeaders = secret
		if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LLMSecretHeaders" {
			t.Fatalf("%s: refusal %+v, want placement_credential on ProxyConfig.LLMSecretHeaders", trust, r)
		}
	}
	p := laptopGatewayPlan(types.RunnerOwnerPerson, types.RunnerTrustManagedDevice)
	p.Spec.ProxyConfig.LLMSecretHeaders = secret
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LLMSecretHeaders" {
		t.Fatalf("an admitted gateway with a secret header: refusal %+v, want placement_credential on ProxyConfig.LLMSecretHeaders", r)
	}
	p.Spec.ProxyConfig.LLMSecretHeaders = nil
	if _, r := LocalEligibility(p); r != nil {
		t.Fatalf("the same plan with no secret header was refused: %v", r)
	}
}
