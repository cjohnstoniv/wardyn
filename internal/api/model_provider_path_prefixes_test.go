// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runner"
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
		{"the root", []string{"/"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"repeated trailing slashes", []string{"/deployments//"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
		{"a path parameter", []string{"/deployments;v=1"}, http.StatusBadRequest, reasonModelProviderPathPrefixInvalid},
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

// On a row that lists path_prefixes, the brokered route sends a harness's calls to base_url's path + the
// harness path, so both doors hold that path to the check the run's proxy makes before it adds the
// credential: one that check refuses would withhold it from every call. A row without prefixes is as before.
func TestPathPrefixes_WriteDoorsHoldTheBrokeredPath(t *testing.T) {
	for _, tc := range []struct {
		name     string
		path     string
		prefixes []string
		code     int
	}{
		{"a path parameter, with prefixes", "/tenant;version=1", []string{"/deployments"}, http.StatusBadRequest},
		{"an empty segment, with prefixes", "/tenant//v1", []string{"/deployments"}, http.StatusBadRequest},
		{"an escaped slash, with prefixes", "/a%2Fb", []string{"/deployments"}, http.StatusBadRequest},
		{"a plain path, with prefixes", "/tenant/v1", []string{"/deployments"}, http.StatusOK},
		// An escape that only spells its own byte is stored as typed; the proxy sends it decoded or re-escaped
		// (proxy TestBrokeredRoute_PathPrefixesWithAHarnessPath pins the path it reaches).
		{"an escaped letter, with prefixes", "/tenant%41", []string{"/deployments"}, http.StatusOK},
		{"a non-ASCII name, with prefixes", "/caf\u00e9", []string{"/deployments"}, http.StatusOK},
		{"a path parameter, no prefixes", "/tenant;version=1", nil, http.StatusOK},
		{"an empty segment, no prefixes", "/tenant//v1", nil, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := prefixRow(tc.prefixes...)
			p.Harnesses[1].Path = tc.path // codex-cli
			for _, door := range []struct {
				url  string
				body any
			}{
				{"/api/v1/model-providers", providerBlock(p)},
				{"/api/v1/site-config", types.SiteConfig{ModelProviders: providerBlock(p)}},
			} {
				if tc.code == http.StatusOK && door.url == "/api/v1/site-config" {
					continue // the site-config door's own accept path is not this check's
				}
				fake := &fakeSiteConfigStore{}
				srv, _ := newSiteConfigHarness(t, fake)
				raw, _ := json.Marshal(door.body)
				w := do(t, srv, http.MethodPut, door.url, adminToken, string(raw))
				if w.Code != tc.code {
					t.Fatalf("PUT %s = %d %s, want %d", door.url, w.Code, w.Body, tc.code)
				}
				if tc.code == http.StatusOK {
					if fake.putSeen == nil || fake.putSeen.ModelProviders.Providers[0].Harnesses[1].Path != tc.path {
						t.Errorf("PUT %s did not store the harness path %q", door.url, tc.path)
					}
					continue
				}
				var body errorBody
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Reason != reasonModelProviderPathPrefixInvalid || body.Field != "harnesses.codex-cli.path" || fake.putSeen != nil {
					t.Errorf("PUT %s: reason=%q field=%q stored=%v, want %s on harnesses.codex-cli.path and nothing stored",
						door.url, body.Reason, body.Field, fake.putSeen != nil, reasonModelProviderPathPrefixInvalid)
				}
			}
		})
	}
}

// PUT /site-config runs the same check and names the same reason and field.
func TestPathPrefixes_SiteConfigDoorNamesTheReason(t *testing.T) {
	fake := &fakeSiteConfigStore{}
	srv, _ := newSiteConfigHarness(t, fake)
	raw, _ := json.Marshal(types.SiteConfig{ModelProviders: providerBlock(prefixRow("/inference"))})
	w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, string(raw))
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusBadRequest || body.Reason != reasonModelProviderPathPrefixInvalid || body.Field != "path_prefixes" ||
		!strings.Contains(body.Error, "overlaps base_url's path") {
		t.Fatalf("PUT /site-config = %d %s, want 400 %s on field path_prefixes", w.Code, w.Body, reasonModelProviderPathPrefixInvalid)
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
	two, swapped := prefixRow("/deployments", "/batch"), prefixRow("/batch", "/deployments")
	if providerAddressChanged(two, swapped) || providerAddressDigest(two) != providerAddressDigest(swapped) {
		t.Error("the same prefixes in another order changed the address, purging every sign-in")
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
	if err != nil || !slices.Equal(rule.PathPrefixes, []string{"/inference", "/deployments"}) || rule.Host != "gateway.corp.example" || rule.Port != 443 {
		t.Fatalf("rule = %+v, %v", rule, err)
	}
	custom := prefixRow("/deployments")
	custom.BaseURL = "https://gateway.corp.example:8443/inference"
	raw, _ = json.Marshal(providerKeyGrantScope(run, headerLane(t, custom, "codex-cli")))
	if rule, err := injectionRuleFromScope(raw); err != nil || rule.Port != 8443 {
		t.Errorf("custom port rule = %+v, %v; want port 8443", rule, err)
	}
	plain := providerKeyGrantScope(run, headerLane(t, prefixRow(), "codex-cli"))
	for _, k := range []string{"path_prefixes", "port"} {
		if _, has := plain[k]; has {
			t.Errorf("a provider with no prefixes put %s in its scope", k)
		}
	}
	for _, bad := range []string{`"port":443`, `"port":70000,"path_prefixes":["/a"]`, `"path_prefixes":["/a"]`, `"port":0,"path_prefixes":["/a"]`} {
		if _, err := injectionRuleFromScope([]byte(`{"host":"h.test","secret_name":"k",` + bad + `}`)); err == nil || !strings.Contains(err.Error(), "port") {
			t.Errorf("scope %s decoded: %v", bad, err)
		}
	}
	for _, bad := range []string{"/a/../b", "deployments", "/a%2Fb", "/a;v=1", "/déployments"} {
		// A valid port, so only the prefix refusal itself can refuse these.
		if _, err := injectionRuleFromScope([]byte(`{"host":"h.test","secret_name":"k","port":443,"path_prefixes":["` + bad + `"]}`)); err == nil || !strings.Contains(err.Error(), "path_prefixes entry") {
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

// A key grant keeps the path scope dispatch wrote into the run's rule, so a person's key saved again after
// an edit purged it must not resolve into an old scope. Each case dispatches, edits the row, replaces the
// owner's stored key, and resolves the grant once more.
func TestPathPrefixes_KeyGrantScopeIsBoundAcrossAKeySave(t *testing.T) {
	row := func(prefixes ...string) types.ModelProvider {
		p := mpKeyProvider("corp", "uid-e", types.ModelProviderCustomEndpoint, types.ProviderHarness{Harness: "codex-cli", Path: "/v1", Model: "gpt-5-codex"})
		p.BaseURL, p.PathPrefixes = "https://llm.corp.example/inference", prefixes
		p.Auth = &types.ProviderAuth{Header: "api-key", Format: "%s"}
		return p
	}
	withHeader := func(p types.ModelProvider, team string) types.ModelProvider {
		p.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: team}}
		return p
	}
	const newKey = "sk-alice-saved-again-key"
	check := func(t *testing.T, then, now types.ModelProvider, want int, wantPrefix []string, legacy bool) {
		st := &bearerGuardStore{
			run:  types.AgentRun{ID: uuid.New(), Agent: "codex-cli", CreatedBy: mpOwner, ModelProviderID: then.ID},
			site: types.SiteConfig{ModelProviders: providerBlock(then)},
		}
		h, sec := bearerGuardHarness(t, st)
		name := providerSecretName(then.UID, providerKeyPart)
		if err := sec.For(mpOwner).Put(context.Background(), name, []byte(mpOwnerKey)); err != nil {
			t.Fatal(err)
		}
		policy := types.RunPolicySpec{}
		plan, _, grants, ok := mpDispatch(t, h, st, &policy, nil)
		if !ok || len(grants) != 1 {
			t.Fatalf("dispatch ok=%v grants=%d, want one authored grant", ok, len(grants))
		}
		rule, err := injectionRuleFromScope(grants[0].Spec.Scope)
		if err != nil || !slices.Equal(rule.PathPrefixes, wantPrefix) {
			t.Fatalf("rule path_prefixes = %v (%v), want %v", rule.PathPrefixes, err, wantPrefix)
		}
		if gw := "llm.corp.example:443"; (len(then.PathPrefixes) > 0) != (slices.Contains(plan.bedrockMITMHosts, gw) && plan.mitmCACertPEM != "") {
			t.Errorf("MITM hosts %v, CA set %v: want %s terminated exactly when the row lists prefixes", plan.bedrockMITMHosts, plan.mitmCACertPEM != "", gw)
		}
		h.broker.minted = broker.Minted{Kind: types.GrantAPIKey, JTI: "j1", Injection: &rule}
		if legacy { // the grant as a release before the stamp stored it: no scope_digest key at all
			stripScopeDigest(t, &st.grants[len(st.grants)-1])
		}

		st.site.ModelProviders = providerBlock(now)
		if err := sec.For(mpOwner).Put(context.Background(), name, []byte(newKey)); err != nil { // the owner saves a key again
			t.Fatal(err)
		}
		rr := do(t, h.srv, http.MethodGet, "/api/v1/internal/injection/"+grants[0].ID.String(), h.mintRunToken(t, st.run.ID), "")
		if rr.Code != want {
			t.Fatalf("resolve = %d %s, want %d", rr.Code, rr.Body.String(), want)
		}
		if want != http.StatusOK {
			if !strings.Contains(rr.Body.String(), "provider_changed") || strings.Contains(rr.Body.String(), newKey) {
				t.Errorf("body %s, want provider_changed and no key", rr.Body.String())
			}
			// A run dispatched after the edit is authored for the row as it now stands, and resolves.
			_, _, fresh, ok := mpDispatch(t, h, st, &policy, nil)
			if !ok || len(fresh) != 1 {
				t.Fatalf("redispatch ok=%v grants=%d, want one authored grant", ok, len(fresh))
			}
			freshRule, err := injectionRuleFromScope(fresh[0].Spec.Scope)
			if err != nil {
				t.Fatal(err)
			}
			h.broker.minted = broker.Minted{Kind: types.GrantAPIKey, JTI: "j2", Injection: &freshRule}
			if rr := do(t, h.srv, http.MethodGet, "/api/v1/internal/injection/"+fresh[0].ID.String(), h.mintRunToken(t, st.run.ID), ""); rr.Code != http.StatusOK {
				t.Errorf("a grant dispatched after the edit = %d %s, want 200", rr.Code, rr.Body.String())
			}
			return
		}
		var got injectionResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || got.Value != newKey {
			t.Errorf("resolved %+v (%v), want the key saved again", got, err)
		}
	}
	for _, tc := range []struct {
		name       string
		then, now  types.ModelProvider
		want       int
		wantPrefix []string // the rule dispatch wrote
	}{
		{"no change", row("/deployments"), row("/deployments"), http.StatusOK, []string{"/inference", "/deployments"}},
		{"a prefix removed", row("/deployments", "/batch"), row("/deployments"), http.StatusForbidden, []string{"/inference", "/deployments", "/batch"}},
		{"a prefix added", row("/deployments"), row("/deployments", "/batch"), http.StatusForbidden, []string{"/inference", "/deployments"}},
		{"base_url's path moved", row("/deployments"), func() types.ModelProvider {
			p := row("/deployments")
			p.BaseURL = "https://llm.corp.example/v2"
			return p
		}(), http.StatusForbidden, []string{"/inference", "/deployments"}},
		{"base_url's port moved", row("/deployments"), func() types.ModelProvider {
			p := row("/deployments")
			p.BaseURL = "https://llm.corp.example:8443/inference"
			return p
		}(), http.StatusForbidden, []string{"/inference", "/deployments"}},
		// What the rule does not carry leaves a running run's credential as it is.
		{"a second harness added", row("/deployments"), func() types.ModelProvider {
			p := row("/deployments")
			p.Harnesses = append(p.Harnesses, types.ProviderHarness{Harness: stepRunAgent, Path: "/anthropic"})
			return p
		}(), http.StatusOK, []string{"/inference", "/deployments"}},
		{"this harness's model changed", row("/deployments"), func() types.ModelProvider {
			p := row("/deployments")
			p.Harnesses[0].Model = "gpt-5.1-codex"
			return p
		}(), http.StatusOK, []string{"/inference", "/deployments"}},
		// A gateway may route on an extra header, and the run's proxy keeps sending the old one: the old grant
		// stays refused after the edit and a key saved again, and only a new dispatch's grant resolves.
		{"an extra header edited", func() types.ModelProvider {
			p := row("/deployments")
			p.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: "platform"}}
			return p
		}(), func() types.ModelProvider {
			p := row("/deployments")
			p.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: "research"}}
			return p
		}(), http.StatusForbidden, []string{"/inference", "/deployments"}},
		{"no prefixes then, prefixes now set", row(), row("/deployments"), http.StatusForbidden, nil},
		{"no prefixes then or now", row(), row(), http.StatusOK, nil},
		// A row with neither is stamped too, so the first header and the removal of the last one move it.
		{"no prefixes, the first header added", row(), withHeader(row(), "platform"), http.StatusForbidden, nil},
		{"no prefixes, the last header removed", withHeader(row(), "platform"), row(), http.StatusForbidden, nil},
		// A row without prefixes but with an extra header is bound the same way: the header may route.
		{"no prefixes, a header edited", withHeader(row(), "platform"), withHeader(row(), "research"), http.StatusForbidden, nil},
		{"no prefixes, a header, a second harness added", withHeader(row(), "platform"), func() types.ModelProvider {
			p := withHeader(row(), "platform")
			p.Harnesses = append(p.Harnesses, types.ProviderHarness{Harness: stepRunAgent, Path: "/anthropic"})
			return p
		}(), http.StatusOK, nil},
		{"no prefixes, a header, this harness's model changed", withHeader(row(), "platform"), func() types.ModelProvider {
			p := withHeader(row(), "platform")
			p.Harnesses[0].Model = "gpt-5.1-codex"
			return p
		}(), http.StatusOK, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.then, tc.now, tc.want, tc.wantPrefix, false) })
	}
	// A grant stored before this release keeps its credential on a row with no prefix, across a header edit
	// too (the documented exception), and is refused once the row lists a prefix.
	t.Run("a grant from before this release, a header edited", func(t *testing.T) {
		check(t, withHeader(row(), "platform"), withHeader(row(), "research"), http.StatusOK, nil, true)
	})
	t.Run("a grant from before this release, no change", func(t *testing.T) {
		check(t, withHeader(row(), "platform"), withHeader(row(), "platform"), http.StatusOK, nil, true)
	})
	t.Run("a grant from before this release, prefixes added", func(t *testing.T) {
		check(t, withHeader(row(), "platform"), withHeader(row("/deployments"), "platform"), http.StatusForbidden, nil, true)
	})
}

// stripScopeDigest rewrites a stored grant's snapshot without its scope_digest key, as a release before the
// stamp wrote it.
func stripScopeDigest(t *testing.T, g *types.CredentialGrant) {
	t.Helper()
	var sc map[string]json.RawMessage
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(g.Spec.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(sc["snapshot"], &snap); err != nil || snap["scope_digest"] == nil {
		t.Fatalf("snapshot %s (%v): want a stamped scope_digest to strip", sc["snapshot"], err)
	}
	delete(snap, "scope_digest")
	sc["snapshot"] = mustJSON(snap)
	g.Spec.Scope = mustJSON(sc)
}

func TestPathPrefixes_KeyScopeHolds(t *testing.T) {
	p := prefixRow("/deployments")
	if !providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(p)}, p) {
		t.Error("an unchanged row refused its own grant")
	}
	if providerKeyScopeHolds(providerGrantSnapshot{}, p) {
		t.Error("a grant with no digest held on a row that lists prefixes")
	}
	if !providerKeyScopeHolds(providerGrantSnapshot{}, prefixRow()) {
		t.Error("a grant with no digest refused on a row with no prefixes: legacy grants must keep working")
	}
	if providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(p)}, prefixRow()) {
		t.Error("a scoped grant held after every prefix was removed")
	}
	// Every custom_endpoint row is stamped, a row with neither prefixes nor headers included, and its digest
	// differs from the same row with a header; another kind is not stamped.
	h := prefixRow()
	h.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: "platform"}}
	bare := providerKeyScopeDigest(prefixRow())
	if bare == "" || providerKeyScopeDigest(h) == "" || bare == providerKeyScopeDigest(h) {
		t.Errorf("digest with neither %q, with a header %q: want two different non-empty ones", bare, providerKeyScopeDigest(h))
	}
	if providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: bare}, h) || providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(h)}, prefixRow()) {
		t.Error("a grant held across the first header added or the last one removed")
	}
	other := prefixRow()
	other.Kind = types.ModelProviderOpenAIAPIKey
	if d := providerKeyScopeDigest(other); d != "" {
		t.Errorf("an %s row digested %q, want none", other.Kind, d)
	}
	edited := h
	edited.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: "research"}}
	if providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(h)}, edited) {
		t.Error("a grant held after the extra header it was dispatched with was edited")
	}
}

// Through the whole dispatch to the runner: a provider with prefixes gives the run's proxy its gateway as
// a terminated host, the run's own CA and a credential rule narrowed to base_url's path and the prefixes
// on base_url's port. The same provider with none gets neither the host nor a CA, so each term above is
// the prefixes' own.
func TestPathPrefixes_DispatchReachesTheRunnerSpec(t *testing.T) {
	launch := func(t *testing.T, p types.ModelProvider) runner.SandboxSpec {
		t.Helper()
		h := newHarness(t)
		ws := types.Workspace{ID: uuid.New(), Status: types.WorkspaceScanned}
		fake := newRecordLLMModeStore(ws)
		fake.sc = types.SiteConfig{ModelProviders: providerBlock(p)}
		fr := &fakeRunner{}
		cfg := baseTestConfig(h, fake)
		cfg.Runner, cfg.Broker = fr, h.broker
		sec := &memSecrets{m: map[string][]byte{}}
		_ = sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey))
		cfg.Secrets = sec
		if _, _, err := New(cfg).launchRecordRun(context.Background(), mpOwner, ws, "build", "build", false); err != nil {
			t.Fatalf("launchRecordRun: %v", err)
		}
		return fr.lastSpec
	}
	const gw = "gateway.corp.example:443"
	rule := func(spec runner.SandboxSpec) (egress.InjectionRule, bool) {
		for _, g := range spec.ProxyConfig.Injection {
			if g.Rule.SecretName == providerSecretName("uid-prefixes", providerKeyPart) {
				return g.Rule, true
			}
		}
		return egress.InjectionRule{}, false
	}

	spec := launch(t, prefixRow("/deployments"))
	if !slices.Contains(spec.ProxyConfig.MITMHosts, gw) || spec.ProxyConfig.MITMCACertPEM == "" || spec.ProxyConfig.MITMCAKeyPEM == "" {
		t.Errorf("MITM hosts %v, CA set %v: want %s terminated with the run's own CA", spec.ProxyConfig.MITMHosts, spec.ProxyConfig.MITMCACertPEM != "", gw)
	}
	if r, ok := rule(spec); !ok || !slices.Equal(r.PathPrefixes, []string{"/inference", "/deployments"}) || r.Port != 443 || r.Host != "gateway.corp.example" {
		t.Errorf("credential rule = %+v (found %v), want base_url's path and the prefix on port 443", r, ok)
	}

	plain := launch(t, prefixRow())
	if slices.Contains(plain.ProxyConfig.MITMHosts, gw) || plain.ProxyConfig.MITMCACertPEM != "" {
		t.Errorf("no prefixes: MITM hosts %v, CA set %v; want neither", plain.ProxyConfig.MITMHosts, plain.ProxyConfig.MITMCACertPEM != "")
	}
	if r, ok := rule(plain); !ok || r.PathPrefixes != nil || r.Port != 0 {
		t.Errorf("no prefixes: credential rule = %+v (found %v), want the rule as before", r, ok)
	}
}
