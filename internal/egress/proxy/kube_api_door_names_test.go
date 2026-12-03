// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A segment holding a character no Kubernetes name has is refused before a token is minted, so
// the path the API server reads is the path the door judged.
func TestKubeAPI_RefusesASegmentOutsideKubernetesNames(t *testing.T) {
	for _, target := range []string{
		"/api/v1/namespaces/team-a/pods/secrets#x",
		"/api/v1/namespaces/team-a/pods/a;b",
		`/api/v1/namespaces/team-a/pods/a\b`,
		"/api/v1/namespaces/team-a/pods/a@b",
		"/apis/apps/v1/namespaces/team-a/deployments/secrets#x",
	} {
		t.Run(target, func(t *testing.T) {
			h := newKubeHarness(t, kubeOpts{trustCA: true})
			h.mustRefuse(t, target, h.tunnel(t, http.MethodGet, target), kubeAPIRefused)
		})
	}
	t.Run("an RBAC name with a colon is admitted", func(t *testing.T) {
		const target = "/apis/rbac.authorization.k8s.io/v1/namespaces/team-a/rolebindings/system:auth-delegator"
		h := newKubeHarness(t, kubeOpts{trustCA: true})
		if rec := h.tunnel(t, http.MethodGet, target); rec.Code != http.StatusOK {
			t.Fatalf("status %d body %s", rec.Code, rec.Body)
		}
		if seen := h.upstreamSaw(); len(seen) != 1 || seen[0] != "GET "+target+" "+kubeToken {
			t.Fatalf("the API server saw %q", seen)
		}
	})
}

// A row that lists the secrets namespace could never be reached, because the door refuses every
// path with a secrets segment, so the config is refused at start.
func TestKubeAPI_ConfigRefusesTheSecretsNamespace(t *testing.T) {
	cfg := func(namespaces ...string) *Config {
		return &Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key",
			KubeAPI: &KubeAPIGrant{Host: "k8s.example.com", Port: 6443, Namespaces: namespaces},
			Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: "k8s.example.com", Header: "Authorization",
				SecretName: "wardyn-cli-1b4e28ba-2fa1-11d2-883f-0016d3cca427-kubectl", RequireTLS: true}, GrantID: uuid.New()}}}
	}
	if err := cfg("team-a").validateKubeAPI(); err != nil {
		t.Fatalf("a row without secrets = %v", err)
	}
	err := cfg("team-a", "secrets").validateKubeAPI()
	if err == nil || !strings.Contains(err.Error(), "secrets") || !strings.Contains(err.Error(), "namespaces[1]") {
		t.Fatalf("a row listing secrets = %v, want an error naming secrets and namespaces[1]", err)
	}
}
