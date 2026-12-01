// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider can list path_prefixes on base_url's own host that get the same person's
// credential. The rows below pin the write door (accepted, and refused with its own reason and field),
// the address rule, the grant scope dispatch authors and the tunnel host it asks the proxy to terminate.

func prefixRow(prefixes ...string) types.ModelProvider {
	p := endpointProvider()
	p.UID = "uid-prefixes"
	p.BaseURL = "https://gateway.corp.example/inference"
	p.PathPrefixes = prefixes
	return p
}

func TestPathPrefixes_WriteDoor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prefixes []string
		code     int
		reason   string
	}{
		{"one prefix", []string{"/deployments"}, http.StatusOK, ""},
		{"a trailing slash is normalised", []string{"/deployments/"}, http.StatusOK, ""},
		{"traversal", []string{"/deployments/../admin"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"encoded traversal", []string{"/deployments/%2e%2e/admin"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"a host", []string{"https://other.example/deployments"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"overlaps base_url", []string{"/inference/v2"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"a duplicate", []string{"/deployments", "/deployments/"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"past the cap", []string{"/a", "/b", "/c", "/d", "/e", "/f", "/g", "/h", "/i"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSiteConfigStore{}
			srv, _ := newSiteConfigHarness(t, fake)
			raw, _ := json.Marshal(providerBlock(prefixRow(tc.prefixes...)))
			w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw))
			if w.Code != tc.code {
				t.Fatalf("PUT = %d %s, want %d", w.Code, w.Body, tc.code)
			}
			if tc.code == http.StatusOK {
				got := fake.putSeen.ModelProviders.Providers[0].PathPrefixes
				if !slices.Equal(got, []string{"/deployments"}) {
					t.Errorf("stored path_prefixes = %v, want [/deployments]", got)
				}
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reason != tc.reason || body.Field != "path_prefixes" {
				t.Errorf("reason=%q field=%q, want %q and path_prefixes", body.Reason, body.Field, tc.reason)
			}
			if fake.putSeen != nil {
				t.Error("a refused block was stored")
			}
		})
	}
}

// PUT /site-config runs the same check and names the same reason.
func TestPathPrefixes_SiteConfigDoorNamesTheReason(t *testing.T) {
	fake := &fakeSiteConfigStore{}
	srv, _ := newSiteConfigHarness(t, fake)
	raw, _ := json.Marshal(types.SiteConfig{ModelProviders: providerBlock(prefixRow("/inference"))})
	w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, string(raw))
	if w.Code != http.StatusBadRequest || reasonOf(t, w) != reasonModelProviderPathPrefixInvalid {
		t.Fatalf("PUT /site-config = %d %s, want 400 %s", w.Code, w.Body, reasonModelProviderPathPrefixInvalid)
	}
}

// A prefix edit is an address change, as a harness path edit is: the credential goes somewhere new.
func TestPathPrefixes_AreAPartOfTheAddress(t *testing.T) {
	base := prefixRow("/deployments")
	for name, next := range map[string]types.ModelProvider{
		"added":   prefixRow("/deployments", "/batch"),
		"changed": prefixRow("/deployments-v2"),
		"removed": prefixRow(),
	} {
		if !providerAddressChanged(base, next) || providerAddressDigest(base) == providerAddressDigest(next) {
			t.Errorf("%s: the address did not change", name)
		}
		if !slices.Contains(invalidatedProviderUIDs(providerBlock(base), providerBlock(next)), base.UID) {
			t.Errorf("%s: the provider's credentials are not invalidated", name)
		}
	}
	if providerAddressChanged(base, prefixRow("/deployments")) {
		t.Error("the same prefixes changed the address")
	}
}

// The grant names base_url's path and the prefixes; a provider with none authors the scope it always has.
func TestPathPrefixes_GrantScopeAndRule(t *testing.T) {
	run := types.AgentRun{Agent: "codex-cli"}
	scope := providerKeyGrantScope(run, headerLane(t, prefixRow("/deployments"), "codex-cli"))
	if got, _ := scope["path_prefixes"].([]string); !slices.Equal(got, []string{"/inference", "/deployments"}) {
		t.Fatalf("scope path_prefixes = %v, want [/inference /deployments]", scope["path_prefixes"])
	}
	raw, _ := json.Marshal(scope)
	rule, err := injectionRuleFromScope(raw)
	if err != nil || !slices.Equal(rule.PathPrefixes, []string{"/inference", "/deployments"}) || rule.Host != "gateway.corp.example" {
		t.Fatalf("rule = %+v, %v", rule, err)
	}
	if _, has := providerKeyGrantScope(run, headerLane(t, prefixRow(), "codex-cli"))["path_prefixes"]; has {
		t.Error("a provider with no prefixes put path_prefixes in its scope")
	}
	for _, bad := range []string{"/a/../b", "deployments", "/a%2Fb"} {
		if _, err := injectionRuleFromScope([]byte(`{"host":"h.test","secret_name":"k","path_prefixes":["` + bad + `"]}`)); err == nil || !strings.Contains(err.Error(), "path_prefixes") {
			t.Errorf("path_prefixes %q decoded: %v", bad, err)
		}
	}
}

// A provider with prefixes asks the proxy to terminate its gateway's tunnels (host:port), so a direct
// call can carry the credential; one without, and every other kind, asks nothing.
func TestPathPrefixes_DispatchTerminatesTheGatewayTunnel(t *testing.T) {
	var d providerDispatch
	d.addPathPrefixMITM(headerLane(t, prefixRow("/deployments"), "codex-cli"))
	d.addPathPrefixMITM(headerLane(t, prefixRow("/deployments"), "codex-cli")) // a second lane of the same provider
	if !slices.Equal(d.prefixMITMHosts, []string{"gateway.corp.example:443"}) {
		t.Errorf("prefixMITMHosts = %v, want [gateway.corp.example:443]", d.prefixMITMHosts)
	}
	var n providerDispatch
	n.addPathPrefixMITM(headerLane(t, prefixRow(), "codex-cli"))
	key := openAIProvider()
	key.BaseURL, key.PathPrefixes = "https://llm.corp.example/openai", []string{"/x"}
	n.addPathPrefixMITM(headerLane(t, key, "codex-cli"))
	if n.prefixMITMHosts != nil {
		t.Errorf("prefixMITMHosts = %v, want none", n.prefixMITMHosts)
	}
}
