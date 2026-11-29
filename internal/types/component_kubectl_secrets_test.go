// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types_test

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A kubectl row that lists the secrets namespace is refused when it is saved: the run's kubectl
// refuses every path with a secrets segment, so the namespace could never be reached.
func TestComponentKubectl_RefusesTheSecretsNamespace(t *testing.T) {
	t.Setenv(types.EnvKubectlCLI, "on")
	row := func(namespaces ...string) types.ComponentDefinition {
		return cliDef(&types.ComponentCLI{Kind: "kubectl", Kubectl: &types.CLIKubectl{
			Server: "https://k8s.example.com:6443", CAPEM: testCAPEM(t),
			ServiceAccount: types.CLIServiceAccount{Namespace: "wardyn", Name: "runs"}, Namespaces: namespaces, Access: "read"}})
	}
	if err := row("team-a").Validate(proxy.ValidDomainEntry, false); err != nil {
		t.Fatalf("a row without secrets = %v", err)
	}
	err := row("team-a", "secrets").Validate(proxy.ValidDomainEntry, false)
	if err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Fatalf("a row listing secrets = %v, want an error naming secrets", err)
	}
}
