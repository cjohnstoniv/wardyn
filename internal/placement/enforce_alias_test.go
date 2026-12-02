// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A model provider's alias host shares its rule, and dispatch writes its interception entry beside base_url's:
// the laptop copy keeps both, since without the alias's entry the alias becomes an opaque tunnel with no
// credential, no gateway header strip and no model check. An entry no rule names is still dropped.
func TestEnforce_AliasInterceptionKept(t *testing.T) {
	s := &runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{
		Injection: []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{
			Host: "gw.corp.example", AliasHosts: []string{"gw-apps.corp.example"}, Port: 443, RequireTLS: true,
			SecretName: "provider-key", Header: "Authorization", Format: "Bearer %s",
		}}},
		MITMHosts: []string{"gw.corp.example:443", "gw-apps.corp.example:443", "other.corp.example:443"},
	}}
	strippers["ProxyConfig.MITMHosts"](LocalPlan{}, s)
	if want := []string{"gw.corp.example:443", "gw-apps.corp.example:443"}; !slices.Equal(s.ProxyConfig.MITMHosts, want) {
		t.Fatalf("MITMHosts = %v, want %v", s.ProxyConfig.MITMHosts, want)
	}
}
