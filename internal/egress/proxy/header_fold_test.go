// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// punctuationSpellings is a header name with each '-' written as '_', '.', '~' and '+', in the
// name's own case and in lower case.
func punctuationSpellings(name string) []string {
	var out []string
	for _, sep := range []string{"_", ".", "~", "+"} {
		s := strings.ReplaceAll(name, "-", sep)
		out = append(out, s, strings.ToLower(s))
	}
	return out
}

// A server may read '_' or another punctuation byte as '-', so a credential header written that way
// must go the same as its hyphen spelling. Every name in the fixed list is covered, so a name added
// later is too.
func TestStripSandboxCredentialsPunctuationSpellings(t *testing.T) {
	for _, name := range strippedCredentialHeaders {
		for _, spelling := range punctuationSpellings(name) {
			h := http.Header{}
			h[spelling] = []string{"sandbox"} // a raw key: Set would canonicalise it
			h.Set("X-Keep", "kept")
			stripSandboxCredentials(h, "")
			if _, ok := h[spelling]; ok {
				t.Errorf("%q survived stripSandboxCredentials", spelling)
			}
			if h.Get("X-Keep") != "kept" {
				t.Errorf("an unrelated header was removed while stripping %q", spelling)
			}
		}
	}

	for _, spelling := range append(punctuationSpellings("X-Custom-Auth"), "X-Custom-Auth") {
		h := http.Header{}
		h[spelling] = []string{"sandbox"}
		stripSandboxCredentials(h, "X-Custom-Auth")
		if _, ok := h[spelling]; ok {
			t.Errorf("owned header spelling %q survived", spelling)
		}
	}

	h := http.Header{}
	for _, k := range []string{"X-App-Header", "X.App.Header", "X_App_Header"} {
		h[k] = []string{"a"}
	}
	stripSandboxCredentials(h, "X-Custom-Auth")
	for _, k := range []string{"X-App-Header", "X.App.Header", "X_App_Header"} {
		if _, ok := h[k]; !ok {
			t.Errorf("%q is no credential header and was removed", k)
		}
	}
}

// On a gateway host every sandbox header under a routing prefix goes, ignoring punctuation and case.
// The owned header is kept by its exact name only: another spelling of it would not be overwritten.
func TestStripGatewayRoutingHeadersPunctuationSpellings(t *testing.T) {
	const gw = "portkey.corp.test"
	p := newProxy(Options{
		RunID:        uuid.New(),
		Policy:       CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{gw}}),
		LLMUpstreams: map[string]string{anthropicHost: "https://" + gw + "/v1"},
	})

	routing := []string{
		"x_portkey_config", "X_Portkey_Provider", "x-portkey_api-key", "x.portkey.config",
		"X~Portkey~Provider", "x+portkey+api+key", "X-Portkey-Custom-Host", "x_portkey_Owned", "X.Portkey.Owned",
	}
	h := http.Header{}
	for _, k := range routing {
		h[k] = []string{"sandbox"}
	}
	h.Set("X-Portkey-Owned", "rule")
	h.Set("Content-Type", "application/json")
	h["X_App_Header"] = []string{"a"}
	p.stripGatewayRoutingHeaders(h, gw, "X-Portkey-Owned")

	for _, k := range routing {
		if _, ok := h[k]; ok {
			t.Errorf("%q survived on a gateway host", k)
		}
	}
	if h.Get("X-Portkey-Owned") != "rule" {
		t.Error("the exact owned header was removed")
	}
	if h.Get("Content-Type") == "" || h["X_App_Header"] == nil {
		t.Error("a header outside the routing prefixes was removed")
	}

	other := http.Header{}
	other["x_portkey_config"] = []string{"sandbox"}
	p.stripGatewayRoutingHeaders(other, "other.example", "")
	if _, ok := other["x_portkey_config"]; !ok {
		t.Error("a host that is no gateway had a header removed")
	}
}
