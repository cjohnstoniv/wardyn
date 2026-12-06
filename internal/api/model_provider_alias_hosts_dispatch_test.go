// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The withholding rules for a model provider's grant with alias hosts, through dispatch's ceiling phase
// (reassertCeilingDenies, then the gateway interception prune runs_dispatch.go applies after it) and through a
// revive (reassertProxyCeiling, withholdUnboundInjections, pruneUnpairedInterception).

const (
	adGW    = "gateway.corp.example"
	adAlias = "gw-apps.corp.example"
)

func aliasGrant() runner.InjectionGrant {
	return runner.InjectionGrant{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: adGW, Header: "Authorization", Format: "Bearer %s",
		SecretName: providerSecretName("uid-prefixes", providerKeyPart), Port: 443, RequireTLS: true, AliasHosts: []string{adAlias}}}
}

// ceilingPhase runs dispatch's ceiling phase over one provider grant with aliases and an unrelated component
// rule, as runs_dispatch.go does, and returns what is left.
func ceilingPhase(t *testing.T, allowed []string, c dispatchCeiling, layers []sealLayer, rows []types.CredentialGrant, grant runner.InjectionGrant) (inj []runner.InjectionGrant, mitm []string, audit *recRecorder, run types.AgentRun) {
	t.Helper()
	srv, _, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunPending)
	policy := types.RunPolicySpec{AllowedDomains: allowed}
	inj = []runner.InjectionGrant{grant, componentRule("open.example")}
	mitm = []string{adAlias + ":443", "bedrock-runtime.us-east-1.amazonaws.com:443"}
	p := dispatchParams{}
	var llm llmTransport
	before := slices.Clone(inj)
	srv.reassertCeilingDenies(context.Background(), run, &policy, &inj, c, layers, rows, &p, map[string]string{}, &llm, &mitm, &p.Components.MITMHosts)
	mitm = pruneWithheldGatewayInterception(before, inj, mitm)
	return inj, mitm, audit, run
}

func wantProviderWithheld(t *testing.T, inj []runner.InjectionGrant, mitm []string) {
	t.Helper()
	if len(inj) != 1 || inj[0].Rule.Host != "open.example" {
		t.Errorf("injections = %+v, want only the unrelated rule", inj)
	}
	if slices.ContainsFunc(mitm, func(e string) bool { return strings.HasPrefix(e, adAlias) || strings.HasPrefix(e, adGW) }) {
		t.Errorf("MITM hosts = %v, want neither name of the withheld grant", mitm)
	}
	if !slices.Contains(mitm, "bedrock-runtime.us-east-1.amazonaws.com:443") {
		t.Errorf("MITM hosts = %v, want every other entry kept", mitm)
	}
}

// The base host is bound and the alias is not, through a ceiling deny the provider lane's allowlist cannot
// outlive: the grant goes, and is named by its base host.
func TestDispatch_UnboundAliasWithholdsTheGrant(t *testing.T) {
	inj, mitm, audit, run := ceilingPhase(t, []string{adGW, adAlias, "open.example"}, dispatchCeiling{resolved: true, deny: []string{adAlias}, profile: "unit"}, nil, nil, aliasGrant()) // a deny always comes with its profile, which the row names
	wantProviderWithheld(t, inj, mitm)
	if ev := findAudit(audit.snapshot(), run.ID, "run.ceiling.reassert", "success"); ev == nil || !strings.Contains(string(ev.Data), `"dropped_injection_hosts":["`+adGW+`"]`) {
		t.Errorf("run.ceiling.reassert = %v, want the grant named by its base host", ev)
	}
	// No ceiling at all, and the alias not in the policy's allowlist: the binding check withholds it.
	inj, mitm, _, _ = ceilingPhase(t, []string{adGW, "open.example"}, dispatchCeiling{resolved: true}, nil, nil, aliasGrant())
	wantProviderWithheld(t, inj, mitm)
}

// A layer that withholds the alias alone withholds the whole grant.
func TestDispatch_WithheldAliasWithholdsTheGrant(t *testing.T) {
	inj, mitm, _, _ := ceilingPhase(t, []string{adGW, adAlias, "open.example"}, dispatchCeiling{resolved: true}, []sealLayer{denyOnlyLayer(adAlias)}, nil, aliasGrant())
	wantProviderWithheld(t, inj, mitm)
}

// A ceiling that names the base host only never lets the alias carry the credential: denying the base host
// withholds the grant on every name.
func TestAliasHosts_BaseOnlyCeilingCannotExtendDelivery(t *testing.T) {
	inj, mitm, _, _ := ceilingPhase(t, []string{adGW, adAlias, "open.example"}, dispatchCeiling{resolved: true, deny: []string{adGW}}, nil, nil, aliasGrant())
	wantProviderWithheld(t, inj, mitm)
	// The revive half: the revived policy binds the base host only.
	rule := aliasGrant().Rule
	cfg := &proxy.Config{Policy: types.RunPolicySpec{AllowedDomains: []string{adGW}}, Injection: []proxy.InjectionConfig{{InjectionRule: rule}}}
	if hosts := withholdUnboundInjections(cfg); !slices.Equal(hosts, []string{adGW}) || len(cfg.Injection) != 0 {
		t.Errorf("revive withheld %v, kept %d rules: an unbound alias must withhold the whole credential", hosts, len(cfg.Injection))
	}
	cfg = &proxy.Config{Policy: types.RunPolicySpec{AllowedDomains: []string{adGW, adAlias}}, Injection: []proxy.InjectionConfig{{InjectionRule: rule}}}
	if hosts := withholdUnboundInjections(cfg); hosts != nil || len(cfg.Injection) != 1 {
		t.Errorf("every name bound: withheld %v", hosts)
	}
}

// The provider grant with aliases is still withheld by a layer naming its pairing, by a scopeless api_key
// entry, and by a deny on the alias alone (grantHosts), through dispatch's ceiling phase.
func TestAliasHosts_DeniesStillHold(t *testing.T) {
	grant := aliasGrant()
	scope, _ := json.Marshal(map[string]any{"host": adGW, "header": "Authorization", "format": "Bearer %s", "secret_name": grant.Rule.SecretName,
		"port": 443, "require_tls": true, "alias_hosts": []string{adAlias}})
	row := types.CredentialGrant{ID: grant.GrantID, Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: scope}}
	pairing, _ := json.Marshal(map[string]any{"host": adGW, "secret_name": grant.Rule.SecretName, "require_tls": true}) // the pairing names the grant's TLS-only bit too
	for name, layer := range map[string]sealLayer{
		"pairing":   {withheldGrants: []types.GrantSpec{{Kind: types.GrantAPIKey, Scope: pairing}}},
		"scopeless": {withheldGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}},
		"alias":     denyOnlyLayer(adAlias),
	} {
		inj, _, _, _ := ceilingPhase(t, []string{adGW, adAlias, "open.example"}, dispatchCeiling{resolved: true}, []sealLayer{layer}, []types.CredentialGrant{row}, grant)
		if slices.ContainsFunc(inj, func(g runner.InjectionGrant) bool { return g.GrantID == grant.GrantID }) {
			t.Errorf("%s: the provider grant was delivered", name)
		}
	}
	if !(withholding{deny: []string{adAlias}}).credentialWithheld(row.Spec) {
		t.Error("a deny on the alias alone did not withhold the grant (grantHosts)")
	}
}

// Another injection's rule leaves the provider grant and its alias entry alone, and the provider grant's
// withholding takes no other rule's interception entry with it.
func TestDispatch_AliasHostStripsOtherInjections(t *testing.T) {
	other := componentRule("other.example")
	before := []runner.InjectionGrant{aliasGrant(), other}
	mitm := []string{adAlias + ":443", "other.example:443"}
	if got := pruneWithheldGatewayInterception(before, before, slices.Clone(mitm)); !slices.Equal(got, mitm) {
		t.Errorf("nothing withheld, MITM hosts = %v", got)
	}
	if got := pruneWithheldGatewayInterception(before, []runner.InjectionGrant{other}, slices.Clone(mitm)); !slices.Equal(got, []string{"other.example:443"}) {
		t.Errorf("provider grant withheld, MITM hosts = %v, want the other rule's entry kept", got)
	}
	if got := pruneWithheldGatewayInterception(before, []runner.InjectionGrant{before[0]}, slices.Clone(mitm)); !slices.Equal(got, mitm) {
		t.Errorf("a component rule withheld, MITM hosts = %v, want the component's own prune to decide its entry", got)
	}
}

// A provider without alias hosts dispatches the scope and the config it always has: no alias key, no port or
// require_tls of its own, and no alias_origins.
func TestDispatch_NoAliasesIsByteIdentical(t *testing.T) {
	scope := providerKeyGrantScope(types.AgentRun{Agent: "codex-cli"}, headerLane(t, prefixRow(), "codex-cli"))
	for _, k := range []string{"alias_hosts", "port", "require_tls"} {
		if _, has := scope[k]; has {
			t.Errorf("scope carries %s", k)
		}
	}
	var d providerDispatch
	d.addAliasHosts(headerLane(t, prefixRow(), "codex-cli"))
	if d.prefixMITMHosts != nil || d.aliasOrigins != nil {
		t.Errorf("MITM %v origins %v, want none", d.prefixMITMHosts, d.aliasOrigins)
	}
	raw, err := runner.BuildProxyConfig(uuid.New(), runner.ProxyConfig{Injection: []runner.InjectionGrant{{GrantID: uuid.New(),
		Rule: egress.InjectionRule{Host: adGW, SecretName: "k", Header: "Authorization", Format: "Bearer %s"}}}}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"alias_hosts"`, `"alias_origins"`, `"port"`} {
		if strings.Contains(string(raw), k) {
			t.Errorf("a config without aliases carries %s", k)
		}
	}
}

// Dispatch maps each alias to its gateway for the proxy, only where that gateway is one of the run's upstreams.
func TestDispatch_AliasOriginsFollowTheUpstreams(t *testing.T) {
	var d providerDispatch
	d.addAliasHosts(headerLane(t, aliasRow(adAlias), "codex-cli"))
	if !slices.Equal(d.prefixMITMHosts, []string{adAlias + ":443"}) || d.aliasOrigins[adAlias] != adGW+":443" {
		t.Fatalf("MITM %v origins %v", d.prefixMITMHosts, d.aliasOrigins)
	}
	if got := aliasOriginsFor(d.aliasOrigins, map[string]string{"api.openai.com": "https://" + adGW + "/inference"}); got[adAlias] != adGW+":443" {
		t.Errorf("alias_origins = %v, want the alias mapped to its gateway", got)
	}
	for name, up := range map[string]string{
		"not an upstream":         "https://elsewhere.example/v1",
		"same host, another port": "https://" + adGW + ":8443/v1",
		"same host, over http":    "http://" + adGW + "/v1",
		"same host, http on 443":  "http://" + adGW + ":443/v1",
	} {
		if got := aliasOriginsFor(d.aliasOrigins, map[string]string{"api.openai.com": up}); got != nil {
			t.Errorf("%s: alias_origins = %v, want none: the proxy refuses an origin with no https upstream on its port", name, got)
		}
	}
	for _, up := range []string{"https://" + adGW + ":443/v1", "https://" + strings.ToUpper(adGW) + "/v1", "https://" + adGW + ":0443/v1"} {
		if got := aliasOriginsFor(d.aliasOrigins, map[string]string{"api.openai.com": "http://" + adGW + ":8080/v1", "openai": up}); got[adAlias] != adGW+":443" {
			t.Errorf("upstream %s: alias_origins = %v, want the default-443 https upstream matched", up, got)
		}
	}
}

func TestPlaceholder_AliasHostTaken(t *testing.T) {
	s := &Server{}
	allowed := func(string) bool { return true }
	_, _, _, cause := s.authorSecretPlaceholder(context.Background(), types.AgentRun{}, types.GrantSpec{Kind: types.GrantEnvSecret}, adAlias, "s", "v", allowed, []runner.InjectionGrant{aliasGrant()}, false)
	if cause != placeholderCauseHostTaken {
		t.Errorf("cause = %q, want %q for a provider's alias host", cause, placeholderCauseHostTaken)
	}
}

func TestRevive_AliasInterceptionKept(t *testing.T) {
	cfg := &proxy.Config{MITMHosts: []string{adGW + ":443", adAlias + ":443"}, Injection: []proxy.InjectionConfig{{InjectionRule: aliasGrant().Rule}}}
	(&Server{}).pruneUnpairedInterception(cfg)
	if !slices.Equal(cfg.MITMHosts, []string{adGW + ":443", adAlias + ":443"}) {
		t.Errorf("MITM hosts = %v, want both names kept beside their rule", cfg.MITMHosts)
	}
}

// A revive keeps the gateway entry of a run held to a model list when the gateway's grant is gone, and still drops
// the alias entry and every other unpaired one; a run with no list drops the gateway's too.
func TestRevive_ModelLimitedGatewayInterceptionKept(t *testing.T) {
	models := []string{"claude-sonnet"}
	for name, tc := range map[string]struct {
		limit *[]string
		want  []string
	}{
		"model-limited": {&models, []string{adGW + ":443"}},
		"no list":       {nil, nil},
	} {
		cfg := &proxy.Config{AllowedModels: tc.limit, LLMUpstreams: map[string]string{"claude-code": "https://" + adGW},
			MITMHosts: []string{adGW + ":443", adAlias + ":443", "other.example:443"}}
		(&Server{}).pruneUnpairedInterception(cfg)
		if !slices.Equal(cfg.MITMHosts, tc.want) {
			t.Errorf("%s: MITM hosts = %v, want %v", name, cfg.MITMHosts, tc.want)
		}
	}
}

// A run stored before dispatch kept the gateway's entry has none in its config, and a revive builds it from the run's
// model list and routes, for a gateway the revived policy allows: the alias entry and the credential stay withheld.
// A policy that excludes the gateway (not allowed, or denied) leaves it out.
func TestRevive_RebuildsAMissingModelLimitedGatewayEntry(t *testing.T) {
	models := []string{"claude-sonnet"}
	for name, tc := range map[string]struct {
		policy types.RunPolicySpec
		want   []string
	}{
		"allowed":        {types.RunPolicySpec{AllowedDomains: []string{adGW}}, []string{adGW + ":443"}},
		"not allowed":    {types.RunPolicySpec{AllowedDomains: []string{"other.example"}}, nil},
		"denied":         {types.RunPolicySpec{AllowedDomains: []string{adGW}, DeniedDomains: []string{adGW}}, nil},
		"no policy rows": {types.RunPolicySpec{}, nil},
	} {
		cfg := &proxy.Config{AllowedModels: &models, LLMUpstreams: map[string]string{"claude-code": "https://" + adGW},
			Policy: tc.policy, MITMHosts: []string{adAlias + ":443"}}
		(&Server{}).pruneUnpairedInterception(cfg)
		if !slices.Equal(cfg.MITMHosts, tc.want) {
			t.Errorf("%s: MITM hosts = %v, want %v", name, cfg.MITMHosts, tc.want)
		}
		if len(cfg.Injection) != 0 {
			t.Errorf("%s: a rebuilt entry brought back %d credential rules", name, len(cfg.Injection))
		}
	}
}

// The rebuild judges the route as the proxy judges a connection to it: a wildcard that covers the host rebuilds it
// (the grant is withheld, and no credential comes back), a deny of the route's port keeps it out. A bare allow of the host beside an explicit deny of the route's port stays out
// (the ceiling removed that entry), an exact allow of a non-default port is rebuilt for a route on it, and one authored
// for another port rebuilds nothing.
func TestRevive_RebuildJudgesTheRoutesPort(t *testing.T) {
	models := []string{"claude-sonnet"}
	for name, tc := range map[string]struct {
		route  string
		policy types.RunPolicySpec
		want   []string
	}{
		"bare allow, route port denied": {"https://" + adGW + ":8443", types.RunPolicySpec{AllowedDomains: []string{adGW}, DeniedDomains: []string{adGW + ":8443"}}, nil},
		"bare allow, other port denied": {"https://" + adGW + ":8443", types.RunPolicySpec{AllowedDomains: []string{adGW}, DeniedDomains: []string{adGW + ":443"}}, []string{adGW + ":8443"}},
		"exact allow of the route port": {"https://" + adGW + ":8443", types.RunPolicySpec{AllowedDomains: []string{adGW + ":8443"}}, []string{adGW + ":8443"}},
		"exact allow of another port":   {"https://" + adGW, types.RunPolicySpec{AllowedDomains: []string{adGW + ":8443"}}, nil},
		"allow-all":                     {"https://" + adGW, types.RunPolicySpec{AllowAllEgress: true}, []string{adGW + ":443"}},
		"allow-all, route port denied":  {"https://" + adGW + ":8443", types.RunPolicySpec{AllowAllEgress: true, DeniedDomains: []string{adGW + ":8443"}}, nil},
		"covered by a wildcard":         {"https://" + adGW, types.RunPolicySpec{AllowedDomains: []string{"*.corp.example"}}, []string{adGW + ":443"}},
		"wildcard, route port denied":   {"https://" + adGW + ":8443", types.RunPolicySpec{AllowedDomains: []string{"*.corp.example"}, DeniedDomains: []string{adGW + ":8443"}}, nil},
	} {
		cfg := &proxy.Config{AllowedModels: &models, LLMUpstreams: map[string]string{"claude-code": tc.route}, Policy: tc.policy}
		(&Server{}).pruneUnpairedInterception(cfg)
		if !slices.Equal(cfg.MITMHosts, tc.want) {
			t.Errorf("%s: MITM hosts = %v, want %v", name, cfg.MITMHosts, tc.want)
		}
		if len(cfg.Injection) != 0 {
			t.Errorf("%s: the rebuild left %d credential rules", name, len(cfg.Injection))
		}
	}
}

// The rebuilt entry is added once: a config that already holds the gateway's entry, spelled with a scheme, keeps it
// alone.
func TestRevive_RebuildAddsTheGatewayEntryOnce(t *testing.T) {
	models := []string{"claude-sonnet"}
	cfg := &proxy.Config{AllowedModels: &models, LLMUpstreams: map[string]string{"claude-code": "https://" + adGW},
		Policy: types.RunPolicySpec{AllowedDomains: []string{adGW}}, MITMHosts: []string{"https://" + adGW}}
	(&Server{}).pruneUnpairedInterception(cfg)
	if !slices.Equal(cfg.MITMHosts, []string{"https://" + adGW}) {
		t.Errorf("MITM hosts = %v, want the one stored entry", cfg.MITMHosts)
	}
}

func TestRevive_UnboundAliasWithholdsTheGrant(t *testing.T) {
	cfg := &proxy.Config{Policy: types.RunPolicySpec{AllowedDomains: []string{adGW}}, MITMHosts: []string{adGW + ":443", adAlias + ":443"},
		Injection: []proxy.InjectionConfig{{InjectionRule: aliasGrant().Rule}}}
	if hosts := withholdUnboundInjections(cfg); !slices.Equal(hosts, []string{adGW}) || len(cfg.Injection) != 0 {
		t.Fatalf("withheld %v, kept %d rules", hosts, len(cfg.Injection))
	}
	(&Server{}).pruneUnpairedInterception(cfg)
	if len(cfg.MITMHosts) != 0 {
		t.Errorf("MITM hosts = %v, want both entries dropped with the rule", cfg.MITMHosts)
	}
}

func TestRevive_WithheldAliasWithholdsTheGrant(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	cfg := &proxy.Config{RunID: run.ID, Policy: types.RunPolicySpec{AllowedDomains: []string{adGW, adAlias}},
		Injection: []proxy.InjectionConfig{{InjectionRule: aliasGrant().Rule}}}
	re, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, []sealLayer{denyOnlyLayer(adAlias)})
	if rerr != nil {
		t.Fatalf("refused: %+v", rerr)
	}
	if len(cfg.Injection) != 0 || !slices.Contains(re.droppedInjection, adGW) {
		t.Errorf("kept %d rules, dropped %v: a layer withholding the alias must drop the grant", len(cfg.Injection), re.droppedInjection)
	}
}

// A model-limited run keeps its gateway's interception entry when the gateway's grant is withheld, so a direct call
// is read and checked against the model list; the alias entry goes with the grant. A run with no model list loses
// both, as before.
func TestDispatch_WithheldGatewayGrantKeepsTheModelLimitedGatewayEntry(t *testing.T) {
	before := []runner.InjectionGrant{aliasGrant()}
	pruned := pruneWithheldGatewayInterception(before, nil, []string{adGW + ":443", adAlias + ":443", "other.example:443"})
	plan := dispatchLLMPlan{llmUpstreams: map[string]string{"claude-code": "https://" + adGW}}
	if got := keepModelGatewayInterception(true, plan, slices.Clone(pruned)); !slices.Equal(got, []string{"other.example:443", adGW + ":443"}) {
		t.Errorf("model-limited run, MITM hosts = %v, want the other entry and the gateway's, not the alias", got)
	}
	if got := keepModelGatewayInterception(false, plan, slices.Clone(pruned)); !slices.Equal(got, []string{"other.example:443"}) {
		t.Errorf("run with no model list, MITM hosts = %v, want only the other entry", got)
	}
	if got := keepModelGatewayInterception(true, plan, []string{adGW + ":443"}); !slices.Equal(got, []string{adGW + ":443"}) {
		t.Errorf("a gateway entry already kept, MITM hosts = %v, want it once", got)
	}
	withAzure := plan
	withAzure.azure.mitmHosts = []string{adGW + ":443"}
	if got := keepModelGatewayInterception(true, withAzure, slices.Clone(pruned)); !slices.Equal(got, []string{"other.example:443"}) {
		t.Errorf("a gateway the Azure lane already intercepts, MITM hosts = %v, want it not added again", got)
	}
}
