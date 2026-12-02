// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider can list alias_hosts that get the same credential as base_url's host. The rows
// below pin the write door, the address rule and digest, the grant scope and rule dispatch authors, the
// policy-authored refusal, and every name read by the withholding and collision checks.

func aliasRow(aliases ...string) types.ModelProvider {
	p := prefixRow()
	p.AliasHosts = aliases
	return p
}

func TestModelProviders_AliasHostsRefusedWithReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aliases []string
		code    int
		want    string
	}{
		{"one alias", []string{"gw-apps.corp.example"}, http.StatusOK, ""},
		{"normalised", []string{" GW-Apps.Corp.Example. "}, http.StatusOK, ""},
		{"a wildcard", []string{"*.corp.example"}, http.StatusBadRequest, "not a host name"},
		{"an IP address", []string{"10.0.0.7"}, http.StatusBadRequest, "IP address"},
		{"a port", []string{"gw-apps.corp.example:8443"}, http.StatusBadRequest, ""},
		{"a path", []string{"gw-apps.corp.example/v1"}, http.StatusBadRequest, ""},
		{"base_url's host", []string{"gateway.corp.example"}, http.StatusBadRequest, ""},
		{"a duplicate", []string{"gw-apps.corp.example", "GW-APPS.corp.example"}, http.StatusBadRequest, ""},
		{"a vendor's model host", []string{"api.anthropic.com"}, http.StatusBadRequest, ""},
		{"past the cap", []string{"a.corp.example", "b.corp.example", "c.corp.example", "d.corp.example", "e.corp.example",
			"f.corp.example", "g.corp.example", "h.corp.example", "i.corp.example"}, http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSiteConfigStore{}
			srv, _ := newSiteConfigHarness(t, fake)
			raw, _ := json.Marshal(providerBlock(aliasRow(tc.aliases...)))
			w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw))
			if w.Code != tc.code {
				t.Fatalf("PUT = %d %s, want %d", w.Code, w.Body, tc.code)
			}
			if tc.code == http.StatusOK {
				if got := fake.putSeen.ModelProviders.Providers[0].AliasHosts; !slices.Equal(got, []string{"gw-apps.corp.example"}) {
					t.Errorf("stored alias_hosts = %v, want [gw-apps.corp.example]", got)
				}
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reason != reasonModelProviderAliasHostInvalid || body.Field != "alias_hosts" || !strings.Contains(body.Error, tc.want) {
				t.Errorf("reason=%q field=%q error=%q, want %s on alias_hosts", body.Reason, body.Field, body.Error, reasonModelProviderAliasHostInvalid)
			}
			if fake.putSeen != nil {
				t.Error("a refused block was stored")
			}
		})
	}
	// Another kind may not list any.
	key := openAIProvider()
	key.AliasHosts = []string{"gw-apps.corp.example"}
	if err := validateProviderAliasHosts(key); err == nil {
		t.Errorf("an %s row listed alias_hosts", key.Kind)
	}
}

func TestModelProviders_AliasHostOverlapsAnotherProvider(t *testing.T) {
	other := endpointProvider()
	other.ID, other.UID, other.BaseURL = "second", "uid-second", "https://gw-apps.corp.example"
	block := providerBlock(aliasRow("gw-apps.corp.example"), other)
	if err := validateProviderAliasHostOverlaps(block); err == nil || !strings.Contains(err.Error(), "a host carries one provider's credential") {
		t.Errorf("an alias on another provider's host: %v", err)
	}
	other.BaseURL = "https://elsewhere.corp.example"
	other.AliasHosts = []string{"gw-apps.corp.example"}
	if err := validateProviderAliasHostOverlaps(providerBlock(aliasRow("gw-apps.corp.example"), other)); err == nil {
		t.Error("two providers listed the same alias")
	}
	other.AliasHosts = nil
	if err := validateProviderAliasHostOverlaps(providerBlock(aliasRow("gw-apps.corp.example"), other)); err != nil {
		t.Errorf("distinct hosts refused: %v", err)
	}
}

// An alias edit is an address change: the credential goes somewhere new, so every stored one is purged.
func TestModelProviders_AliasHostChangePurgesCredentials(t *testing.T) {
	base := aliasRow("gw-apps.corp.example")
	for name, next := range map[string]types.ModelProvider{
		"added":   aliasRow("gw-apps.corp.example", "gw-b.corp.example"),
		"changed": aliasRow("gw-b.corp.example"),
		"removed": aliasRow(),
	} {
		if !providerAddressChanged(base, next) || providerAddressDigest(base) == providerAddressDigest(next) {
			t.Errorf("%s: the address did not change", name)
		}
		if !slices.Contains(invalidatedProviderUIDs(providerBlock(base), providerBlock(next)), base.UID) {
			t.Errorf("%s: the provider's credentials are not invalidated", name)
		}
	}
	two, swapped := aliasRow("a.corp.example", "b.corp.example"), aliasRow("b.corp.example", "a.corp.example")
	if providerAddressChanged(two, swapped) || providerAddressDigest(two) != providerAddressDigest(swapped) {
		t.Error("the same aliases in another order changed the address")
	}
	if providerAddressDigest(aliasRow()) != providerAddressDigest(prefixRow()) {
		t.Error("a row with no aliases digests differently")
	}
}

// The key grant digest of an alias-free row is today's three-part slice, so no running custom-endpoint
// run's grant stops at upgrade. Goldens computed from sha256(json([base_url, prefixes, headers])).
func TestProviderKeyScopeDigest_UnchangedWithoutAliases(t *testing.T) {
	if got := providerKeyScopeDigest(prefixRow()); got != "49a63400ad2afeae29c093e89cbfedb6aa7ae050dfade7c7015772c2efd9ddb2" {
		t.Errorf("bare row digest = %s, moved", got)
	}
	h := prefixRow("/deployments")
	h.ExtraHeaders = []types.ProviderHeader{{Name: "X-Team", Value: "platform"}}
	if got := providerKeyScopeDigest(h); got != "794ae21a095c54f00bc5088370881f25bad74be5b58e45b035da4cd78a202d97" {
		t.Errorf("row with a prefix and a header digest = %s, moved", got)
	}
	if providerKeyScopeDigest(aliasRow("gw-apps.corp.example")) == providerKeyScopeDigest(prefixRow()) {
		t.Error("a row with aliases digests as one without")
	}
}

func TestProviderKeyScopeHolds_AliasEditStopsTheGrant(t *testing.T) {
	p := aliasRow("gw-apps.corp.example")
	if !providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(p)}, p) {
		t.Error("an unchanged row refused its own grant")
	}
	if providerKeyScopeHolds(providerGrantSnapshot{}, p) {
		t.Error("a grant with no digest held on a row that lists aliases")
	}
	for name, next := range map[string]types.ModelProvider{
		"added":   aliasRow("gw-apps.corp.example", "gw-b.corp.example"),
		"removed": aliasRow(),
	} {
		if providerKeyScopeHolds(providerGrantSnapshot{ScopeDigest: providerKeyScopeDigest(p)}, next) {
			t.Errorf("%s: the grant held after its alias hosts changed", name)
		}
	}
}

func TestModelProviderWriteAudit_AliasHosts(t *testing.T) {
	row := aliasRow("secret-name.corp.internal", "gw-b.corp.example")
	data := modelProviderAuditData(types.ModelProviders{}, types.ModelProviders{Providers: []types.ModelProvider{row}})
	if got, _ := data["alias_hosts"].(map[string]int); got[row.ID] != 2 || len(got) != 1 {
		t.Fatalf("alias_hosts = %#v, want {%q: 2}", data["alias_hosts"], row.ID)
	}
	if body := string(mustJSON(data)); strings.Contains(body, "secret-name") {
		t.Errorf("the audit row names an alias host: %s", body)
	}
	if _, named := modelProviderAuditData(types.ModelProviders{}, *providerBlock(endpointProvider()))["alias_hosts"]; named {
		t.Error("a provider with no aliases names alias_hosts")
	}
	changed := modelProviderAuditData(*providerBlock(aliasRow("a.corp.example")), *providerBlock(aliasRow("b.corp.example")))
	if ids, _ := changed["base_url_changed"].([]string); !slices.Equal(ids, []string{"corp-gateway"}) {
		t.Errorf("base_url_changed = %v, want an alias edit named like any address change", changed["base_url_changed"])
	}
}

// A grant with aliases always carries base_url's port and require_tls, and the rule takes all three.
func TestProviderKeyGrantScope_AliasesSetPortAndTLS(t *testing.T) {
	run := types.AgentRun{Agent: "codex-cli"}
	scope := providerKeyGrantScope(run, headerLane(t, aliasRow("gw-apps.corp.example"), "codex-cli"))
	if got, _ := scope["alias_hosts"].([]string); !slices.Equal(got, []string{"gw-apps.corp.example"}) || scope["port"] != 443 || scope["require_tls"] != true {
		t.Fatalf("scope = %v, want alias_hosts, port 443 and require_tls", scope)
	}
	plain := providerKeyGrantScope(run, headerLane(t, prefixRow(), "codex-cli"))
	for _, k := range []string{"alias_hosts", "port"} {
		if _, has := plain[k]; has {
			t.Errorf("a provider with no aliases put %s in its scope", k)
		}
	}
}

func TestInjectionRuleFromScope_AliasHosts(t *testing.T) {
	raw, _ := json.Marshal(providerKeyGrantScope(types.AgentRun{Agent: "codex-cli"}, headerLane(t, aliasRow("gw-apps.corp.example"), "codex-cli")))
	rule, err := injectionRuleFromScope(raw)
	if err != nil || !slices.Equal(rule.AliasHosts, []string{"gw-apps.corp.example"}) || rule.Port != 443 || !rule.RequireTLS {
		t.Fatalf("rule = %+v, %v", rule, err)
	}
	for _, bad := range []string{
		`"alias_hosts":["a.test"],"require_tls":true`,             // no port
		`"alias_hosts":["a.test"],"port":443`,                     // no require_tls
		`"alias_hosts":["*.test"],"port":443,"require_tls":true`,  // a wildcard
		`"alias_hosts":["h.test"],"port":443,"require_tls":true`,  // its own host
		`"alias_hosts":["1.2.3.4"],"port":443,"require_tls":true`, // an IP address
	} {
		if _, err := injectionRuleFromScope([]byte(`{"host":"h.test","secret_name":"k",` + bad + `}`)); err == nil {
			t.Errorf("scope %s decoded", bad)
		}
	}
}

func TestGrantHosts_IncludesAliasHosts(t *testing.T) {
	g := types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"gateway.corp.example","secret_name":"k","port":443,"require_tls":true,"alias_hosts":["gw-apps.corp.example"]}`)}
	if got := grantHosts(g); !slices.Contains(got, "gateway.corp.example") || !slices.Contains(got, "gw-apps.corp.example") {
		t.Errorf("grantHosts = %v, want the host and its alias", got)
	}
}

// Only a model provider's dispatch-authored grant carries alias_hosts: a policy grant that sets it is
// refused at every policy door, and one that reached a run some other way is skipped at run create.
func TestEligibleGrant_AliasHostsNeverAuthored(t *testing.T) {
	const want = "api_key scope sets alias_hosts: Wardyn sets it for a model provider's grant, never authored"
	for _, sc := range []string{
		`{"host":"api.example.com","secret_name":"corp-token","port":443,"require_tls":true,"alias_hosts":["other.example.com"]}`,
		`{"host":"api.example.com","secret_name":"corp-token","alias_hosts":["other.example.com"]}`, // malformed otherwise too
	} {
		spec := types.RunPolicySpec{MinConfinementClass: types.CC2, EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey, Scope: json.RawMessage(sc)}}}
		for door, err := range map[string]error{
			"strict":  validatePolicySpec(spec),
			"lenient": validatePolicySpecLenient(spec),
			"grant":   validateEligibleGrant(0, spec.EligibleGrants[0]),
			"default": loadPolicySpecFrom(t, spec),
		} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s door, scope %s: err = %v, want %q", door, sc, err, want)
			}
		}
	}

	f := newComponentFixture(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(utCtx("user", "", nil))
	spec := types.RunPolicySpec{EligibleGrants: []types.GrantSpec{
		{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"api.example","secret_name":"person-secret"}`)},
		{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"api.example","secret_name":"person-secret","port":443,"require_tls":true,"alias_hosts":["other.example"]}`)},
	}}
	if _, ok := f.srv.persistRunGrants(context.Background(), httptest.NewRecorder(), r, uuid.New(), time.Now().UTC(), spec, types.PlacementLocal, personalJudgement(storedPolicy(t, f.srv))); !ok {
		t.Fatal("run create refused the grant set")
	}
	if len(f.st.grants) != 1 || strings.Contains(string(f.st.grants[0].Spec.Scope), "alias_hosts") {
		t.Fatalf("persisted %d grants, want the one without alias_hosts", len(f.st.grants))
	}
}

// A ceiling or layer that withholds one name withholds the whole credential: no alias outlives a
// withheld base host, and no base host outlives a withheld alias.
func TestAliasHosts_BaseOnlyCeilingCannotExtendDelivery(t *testing.T) {
	rule := egress.InjectionRule{Host: "gateway.corp.example", SecretName: "k", Port: 443, RequireTLS: true, AliasHosts: []string{"gw-apps.corp.example"}}
	cfg := &proxy.Config{
		Policy:    types.RunPolicySpec{AllowedDomains: []string{"gateway.corp.example"}}, // the alias is not bound
		Injection: []proxy.InjectionConfig{{InjectionRule: rule}},
	}
	if hosts := withholdUnboundInjections(cfg); !slices.Equal(hosts, []string{"gateway.corp.example"}) || len(cfg.Injection) != 0 {
		t.Errorf("withheld %v, kept %d rules: an unbound alias must withhold the whole credential", hosts, len(cfg.Injection))
	}
	cfg = &proxy.Config{
		Policy:    types.RunPolicySpec{AllowedDomains: []string{"gateway.corp.example", "gw-apps.corp.example"}},
		Injection: []proxy.InjectionConfig{{InjectionRule: rule}},
	}
	if hosts := withholdUnboundInjections(cfg); hosts != nil || len(cfg.Injection) != 1 {
		t.Errorf("every name bound: withheld %v", hosts)
	}
}

// An alias interception entry stays while its rule does, and goes with it.
func TestAliasHosts_DeniesStillHold(t *testing.T) {
	s := &Server{}
	rule := egress.InjectionRule{Host: "gateway.corp.example", SecretName: "k", Port: 443, RequireTLS: true, AliasHosts: []string{"gw-apps.corp.example"}}
	cfg := &proxy.Config{MITMHosts: []string{"gw-apps.corp.example:443"}, Injection: []proxy.InjectionConfig{{InjectionRule: rule}}}
	s.pruneUnpairedInterception(cfg)
	if !slices.Equal(cfg.MITMHosts, []string{"gw-apps.corp.example:443"}) {
		t.Errorf("MITM hosts = %v, want the alias kept beside its rule", cfg.MITMHosts)
	}
	cfg.Injection = nil
	s.pruneUnpairedInterception(cfg)
	if len(cfg.MITMHosts) != 0 {
		t.Errorf("MITM hosts = %v, want the alias dropped with its rule", cfg.MITMHosts)
	}
}

func TestCredentialHostCollision_AliasHosts(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	inj := []runner.InjectionGrant{
		{GrantID: a, Rule: egress.InjectionRule{Host: "gateway.corp.example", SecretName: "k", Port: 443, RequireTLS: true, AliasHosts: []string{"shared.corp.example"}}},
		{GrantID: b, Rule: egress.InjectionRule{Host: "shared.corp.example", SecretName: "other"}},
	}
	if grants, found := credentialHostCollision(inj, nil, nil); !found || !slices.Contains(grants, a) || !slices.Contains(grants, b) {
		t.Errorf("collision = %v %v, want an alias meeting another rule's host found", grants, found)
	}
	inj[1].Rule.Host = "elsewhere.corp.example"
	if _, found := credentialHostCollision(inj, nil, nil); found {
		t.Error("distinct names collided")
	}
}

// Through the whole dispatch: the alias reaches the runner spec as a terminated host and on the rule.
func TestAliasHosts_DispatchReachesTheRunnerSpec(t *testing.T) {
	h := newHarness(t)
	ws := types.Workspace{ID: uuid.New(), Status: types.WorkspaceScanned}
	fake := newRecordLLMModeStore(ws)
	p := aliasRow("gw-apps.corp.example")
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
	spec := fr.lastSpec
	if !slices.Contains(spec.ProxyConfig.MITMHosts, "gw-apps.corp.example:443") || spec.ProxyConfig.MITMCACertPEM == "" {
		t.Errorf("MITM hosts %v: want the alias terminated with the run's own CA", spec.ProxyConfig.MITMHosts)
	}
	if !slices.Contains(spec.ProxyConfig.Policy.AllowedDomains, "gw-apps.corp.example") {
		t.Errorf("allowed domains %v: want the alias", spec.ProxyConfig.Policy.AllowedDomains)
	}
	found := false
	for _, g := range spec.ProxyConfig.Injection {
		if g.Rule.SecretName == providerSecretName(p.UID, providerKeyPart) {
			found = slices.Equal(g.Rule.AliasHosts, []string{"gw-apps.corp.example"}) && g.Rule.Port == 443 && g.Rule.RequireTLS
		}
	}
	if !found {
		t.Errorf("no credential rule carries the alias on port 443 with require_tls: %+v", spec.ProxyConfig.Injection)
	}
}
