// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// Only a run whose credential rule names path prefixes needs injection_path_prefixes: an older runner
// would drop them and add the credential on every path of the host. A rule without them names nothing,
// so an older runner keeps every run it took before.
func TestProxySettingsSet_InjectionPathPrefixes(t *testing.T) {
	pc := runner.ProxyConfig{MITMHosts: []string{"gw.corp.example:443"},
		Injection: []runner.InjectionGrant{{Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k"}}}}
	if got := ProxySettingsSet(pc); len(got) != 0 {
		t.Fatalf("a rule without prefixes names %v, want none", got)
	}
	pc.Injection = append(pc.Injection, runner.InjectionGrant{Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k2",
		PathPrefixes: []string{"/inference", "/deployments"}}})
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingInjectionPathPrefixes}) {
		t.Fatalf("a rule with prefixes names %v, want [%s]", got, ProxySettingInjectionPathPrefixes)
	}
}
