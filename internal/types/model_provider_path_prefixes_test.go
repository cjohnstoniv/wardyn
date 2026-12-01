// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func prefixProvider(base string, prefixes ...string) ModelProvider {
	return ModelProvider{ID: "gw", Kind: ModelProviderCustomEndpoint, BaseURL: base, PathPrefixes: prefixes}
}

func TestProviderPathPrefixRefusalAccepts(t *testing.T) {
	for _, p := range []ModelProvider{
		prefixProvider("https://gw.test/inference"),
		prefixProvider("https://gw.test/inference", "/deployments"),
		prefixProvider("https://gw.test/inference", "/deployments", "/v2/batch", "/inferencex"),
		prefixProvider("https://gw.test:8443/api/inference", "/api/deployments"),
		{ID: "k", Kind: ModelProviderAnthropicAPIKey, BaseURL: "https://gw.test/x"},
	} {
		if err := ProviderPathPrefixRefusal(p); err != nil {
			t.Errorf("%s %v: %v", p.BaseURL, p.PathPrefixes, err)
		}
	}
}

func TestProviderPathPrefixRefusalRefuses(t *testing.T) {
	nine := make([]string, MaxProviderPathPrefixes+1)
	for i := range nine {
		nine[i] = fmt.Sprintf("/p%d", i)
	}
	for _, c := range []struct {
		name string
		p    ModelProvider
		want string
	}{
		{"another kind", ModelProvider{Kind: ModelProviderAnthropicAPIKey, BaseURL: "https://gw.test/x", PathPrefixes: []string{"/y"}}, "only to a custom_endpoint"},
		{"cap", prefixProvider("https://gw.test/inference", nine...), "at most 8"},
		{"gateway identity", func() ModelProvider {
			p := prefixProvider("https://gw.test/inference", "/deployments")
			p.GatewayIdentity = &ModelProviderGatewayIdentity{Audience: "gw"}
			return p
		}(), "gateway_identity"},
		{"no leading slash", prefixProvider("https://gw.test/inference", "deployments"), "starting with"},
		{"root", prefixProvider("https://gw.test/inference", "/"), "starting with"},
		{"scheme and host", prefixProvider("https://gw.test/inference", "https://gw.test/deployments"), "starting with"},
		{"network path", prefixProvider("https://gw.test/inference", "//other.test/deployments"), "clean path"},
		{"query", prefixProvider("https://gw.test/inference", "/deployments?x=1"), "plain path"},
		{"fragment", prefixProvider("https://gw.test/inference", "/deployments#x"), "plain path"},
		{"dot dot", prefixProvider("https://gw.test/inference", "/deployments/../admin"), "clean path"},
		{"dot", prefixProvider("https://gw.test/inference", "/./deployments"), "clean path"},
		{"encoded dot dot", prefixProvider("https://gw.test/inference", "/deployments/%2e%2e/admin"), "plain path"},
		{"encoded slash", prefixProvider("https://gw.test/inference", "/deployments%2F..%2Fadmin"), "plain path"},
		{"backslash", prefixProvider("https://gw.test/inference", `/deployments\..\admin`), "plain path"},
		{"trailing slash left on", prefixProvider("https://gw.test/inference", "/deployments/"), "clean path"},
		{"duplicate", prefixProvider("https://gw.test/inference", "/deployments", "/deployments"), "listed twice"},
		{"nested in another", prefixProvider("https://gw.test/inference", "/deployments", "/deployments/app"), "overlaps path_prefixes[0]"},
		{"holds another", prefixProvider("https://gw.test/inference", "/deployments/app", "/deployments"), "overlaps path_prefixes[0]"},
		{"same as base", prefixProvider("https://gw.test/inference", "/inference"), "overlaps base_url's path"},
		{"under base", prefixProvider("https://gw.test/inference", "/inference/v2"), "overlaps base_url's path"},
		{"above base", prefixProvider("https://gw.test/api/inference", "/api"), "overlaps base_url's path"},
		{"base at root", prefixProvider("https://gw.test", "/deployments"), "already reaches every path"},
		{"base path with an escape", prefixProvider("https://gw.test/a%20b", "/deployments"), "cannot anchor"},
		{"base path with an encoded slash", prefixProvider("https://gw.test/api%2Finference", "/deployments"), "without percent escapes"},
		{"base path with an unreserved escape", prefixProvider("https://gw.test/infer%65nce", "/deployments"), "without percent escapes"},
		{"base path with a parameter", prefixProvider("https://gw.test/inference;v=1", "/deployments"), "cannot anchor"},
		{"parameter", prefixProvider("https://gw.test/inference", "/deployments;v=1"), "plain path"},
		{"base port zero", prefixProvider("https://gw.test:0/inference", "/deployments"), "port \"0\""},
	} {
		err := ProviderPathPrefixRefusal(c.p)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", c.name, err, c.want)
		}
	}
}

func TestNormalizeProviderPathPrefix(t *testing.T) {
	for in, want := range map[string]string{" /deployments/ ": "/deployments", "/a/b": "/a/b", "/": "", "": ""} {
		if got := NormalizeProviderPathPrefix(in); got != want {
			t.Errorf("NormalizeProviderPathPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCredentialPathPrefixes(t *testing.T) {
	if got := CredentialPathPrefixes(prefixProvider("https://gw.test/inference")); got != nil {
		t.Errorf("no prefixes: got %v, want nil (the rule stays host-wide)", got)
	}
	got := CredentialPathPrefixes(prefixProvider("https://gw.test/inference/", "/deployments"))
	if want := []string{"/inference", "/deployments"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// With prefixes, each harness path is held to the credential path check, on the wire path the proxy builds
// from it and on its own spelling; without, none is.
func TestBrokeredHarnessPathRefusal(t *testing.T) {
	with := prefixProvider("https://gw.test/inference", "/deployments")
	for path, ok := range map[string]bool{
		"": true, "/": true, "/v1": true, "/v1/": true, "/tenant/v1": true, "/a-b_c.d~e": true, "/a!b": true,
		// An escape that only spells the byte it stands for is sent decoded (%41) or re-escaped (non-ASCII).
		"/tenant%41": true, "/caf\u00e9": true, "/caf%C3%A9": true,
		"/tenant;version=1": false, "/tenant//v1": false, "/tenant/./v1": false, "/tenant/../v1": false, "/tenant/%2e%2e/v1": false,
		"/a%2Fb": false, "/a%5Cb": false, "/a%3Bb": false, "/a%2541b": false, "/a%252Fb": false,
	} {
		if err := BrokeredHarnessPathRefusal(with, path); (err == nil) != ok {
			t.Errorf("path %q with prefixes: refusal %v, want accepted=%v", path, err, ok)
		}
		if err := BrokeredHarnessPathRefusal(prefixProvider("https://gw.test/inference"), path); err != nil {
			t.Errorf("path %q without prefixes: refused (%v), want no check", path, err)
		}
	}
}

// The brokered path the write accepts carries the credential on the data plane's check, for a call path too.
func TestCredentialPathAllowed(t *testing.T) {
	pre := []string{"/inference", "/deployments"}
	for wire, ok := range map[string]bool{
		"/inference/v1/": true, "/inference/v1/messages": true, "/deployments/x": true, "/inferencex/v1": false,
		"/inference/a;b": false, "/inference//v1": false, "/inference/a%2Fb": false, "/inference/a%2541b": false,
	} {
		if got := CredentialPathAllowed(wire, pre); got != ok {
			t.Errorf("CredentialPathAllowed(%q) = %v, want %v", wire, got, ok)
		}
	}
}
