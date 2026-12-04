// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"reflect"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

func TestLocalEligibilityOwnNamespaceAndLateCredential(t *testing.T) {
	path := "ProxyConfig.Injection[0]"
	p := LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{Injection: []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "api.example.com", SecretName: "key"}}}}}, Origins: map[string]CredentialOrigin{path: {Class: ClassOwn, Stored: true, OwnNamespace: true, OwnerOnly: true}}}
	if _, r := LocalEligibility(p); r != nil {
		t.Fatal(r)
	}
	for _, tc := range []struct {
		name   string
		origin CredentialOrigin
	}{
		{"unknown", CredentialOrigin{}},
		{"operator collision", CredentialOrigin{Class: ClassOwn, Stored: true, OwnerOnly: true}},
		{"fallback", CredentialOrigin{Class: ClassOwn, Stored: true, OwnNamespace: true}},
		{"shared", CredentialOrigin{Class: ClassOperator, Stored: true, Delivery: ClassAPIKey}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.Origins[path] = tc.origin
			if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != path {
				t.Fatalf("refusal=%v", r)
			}
		})
	}
	p.Origins[path] = CredentialOrigin{Class: ClassOwn, Stored: true, OwnNamespace: true, OwnerOnly: true}
	p.Spec.SecretEnv = map[string]string{"LATE_TOKEN": "a-secret"}
	if _, r := LocalEligibility(p); r == nil || r.Field != "SandboxSpec.SecretEnv[LATE_TOKEN]" {
		t.Fatalf("late phase escaped: %v", r)
	}
}

func TestLocalEligibilityUnimplementedDeliveryCannotAuthorize(t *testing.T) {
	for _, mode := range []Mode{ModeRefuse, ModeViaOrg} {
		p := LocalPlan{Spec: runner.SandboxSpec{SecretEnv: map[string]string{"TOKEN": "value"}}, Origins: map[string]CredentialOrigin{"SandboxSpec.SecretEnv[TOKEN]": {Class: ClassOperator, Delivery: ClassEnvSecret}}, Delivery: DeliveryPolicy{Classes: map[string]ClassPolicy{ClassEnvSecret: {Mode: mode}}}}
		if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential {
			t.Fatalf("mode %s: %v", mode, r)
		}
	}
}

// A refusal names the class, the runner's trust class and the delivery policy that applied, one exact
// sentence per case. bedrock_bearer has no table row today, so it is judged against one of the same shape.
func TestLocalEligibilityNotDeliveredSentences(t *testing.T) {
	bedrockRow := func(st, field string) []Entry {
		return []Entry{{Struct: st, Field: field, Class: ClassBrokered, Rule: RuleDelivery, Delivery: ClassBedrockBearer, Reason: ReasonPlacementCredential}}
	}
	for _, c := range []struct {
		class   string
		entries entrySource
		path    string
	}{{ClassADOMintedPAT, Entries, adoPath}, {ClassBedrockBearer, bedrockRow, "ProxyConfig.Injection[0]"}} {
		for _, tc := range []struct {
			name   string
			policy map[string]ClassPolicy
			trust  types.RunnerTrustClass
			want   string
		}{
			{"refuse", map[string]ClassPolicy{c.class: {Mode: ModeRefuse}}, types.RunnerTrustPersonal,
				c.class + " credential is not delivered to a local runner of trust class personal (delivery policy: refuse)"},
			{"via_org", map[string]ClassPolicy{c.class: {Mode: ModeViaOrg}}, types.RunnerTrustPersonal,
				c.class + " credential is not delivered to a local runner of trust class personal: via_org delivery of this credential is not built yet (delivery policy: via_org)"},
			{"absent", nil, types.RunnerTrustManagedDevice,
				c.class + " credential is not delivered to a local runner of trust class managed_device (delivery policy: refuse)"},
			{"unknown trust", map[string]ClassPolicy{c.class: {Mode: ModeRefuse}}, "",
				c.class + " credential is not delivered to a local runner of trust class unknown (a runner of unknown trust class gets via_org delivery only)"},
		} {
			if tc.name == "via_org" && c.class == ClassADOMintedPAT {
				continue // built: ado_via_org_test.go judges it
			}
			p := LocalPlan{Delivery: DeliveryPolicy{Classes: tc.policy}, Trust: tc.trust}
			r := classifyCredential(c.entries, c.path, CredentialOrigin{Class: ClassBrokered, Delivery: c.class}, p, reflect.Value{})
			if r == nil || r.Reason != ReasonPlacementCredential || r.Field != c.path || r.Detail != tc.want {
				t.Errorf("%s %s: %+v\n want %q", c.class, tc.name, r, tc.want)
			}
		}
	}
}

func TestLocalEligibilityApprovalGrantAndUnknownKind(t *testing.T) {
	path := "ProxyConfig.Policy.EligibleGrants[0]"
	p := LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{Policy: types.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey, RequiresApproval: true}}}}}, Origins: map[string]CredentialOrigin{path: {Class: ClassOperator, Delivery: ClassAPIKey, GrantKind: types.GrantAPIKey}}}
	if _, r := LocalEligibility(p); r == nil || r.Field != path {
		t.Fatalf("approval credential escaped: %v", r)
	}
	p.Origins[path] = CredentialOrigin{Class: ClassOwn, Stored: true, OwnNamespace: true, OwnerOnly: true, GrantKind: "future_key"}
	if _, r := LocalEligibility(p); r == nil {
		t.Fatal("unknown grant kind admitted")
	}
}

// A run carrying signed identity for a gateway is refused on a local placement: the mint is the
// organisation's, and no runner relays it.
func TestLocalEligibilityRefusesAGatewayIdentityRoute(t *testing.T) {
	p := LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{GatewayIdentity: []proxy.GatewayIdentityRoute{{Host: "gw.corp.example", Port: 443, ProviderID: "p", Audience: "a"}}}}}
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.GatewayIdentity" {
		t.Fatalf("refusal %v, want placement_credential on ProxyConfig.GatewayIdentity", r)
	}
	// A person reads every route's MCP server or provider by name, in one sentence, and never the field.
	mcp := func(key string) proxy.GatewayIdentityRoute {
		return proxy.GatewayIdentityRoute{Host: key + ".corp.example", Port: 443, MCPKey: key, Audience: key}
	}
	provider := proxy.GatewayIdentityRoute{Host: "gw.corp.example", Port: 443, ProviderID: "p", Audience: "a"}
	const tail = " your organisation's run identity, so "
	for _, tc := range []struct {
		routes []proxy.GatewayIdentityRoute
		want   string
	}{
		{[]proxy.GatewayIdentityRoute{provider}, `The model provider "p" sends` + tail + "it runs only on your organisation's remote-hosted runners. Remove it from this run, or run this on a remote-hosted runner."},
		{[]proxy.GatewayIdentityRoute{mcp("tools")}, `The MCP server "tools" sends` + tail + "it runs only on your organisation's remote-hosted runners. Remove it from this run, or run this on a remote-hosted runner."},
		{[]proxy.GatewayIdentityRoute{mcp("a"), mcp("b")}, `The MCP servers "a" and "b" send` + tail + "they run only on your organisation's remote-hosted runners. Remove them from this run, or run this on a remote-hosted runner."},
		{[]proxy.GatewayIdentityRoute{provider, mcp("a"), mcp("b"), mcp("c")}, `The MCP servers "a", "b" and "c" and the model provider "p" send` + tail + "they run only on your organisation's remote-hosted runners. Remove them from this run, or run this on a remote-hosted runner."},
	} {
		p.Spec.ProxyConfig.GatewayIdentity = tc.routes
		if _, r := LocalEligibility(p); r == nil || r.Sentence() != tc.want || r.Field != "ProxyConfig.GatewayIdentity" {
			t.Errorf("refusal %v, want the sentence %q", r, tc.want)
		}
	}
	p.Spec.ProxyConfig.GatewayIdentity = nil
	if _, r := LocalEligibility(p); r != nil {
		t.Fatalf("a plan with no route was refused: %v", r)
	}
}

// The gateway table is never sent, and a plan that needs it (a provider lane routed through a
// gateway) is refused rather than stripped: stripped, the runner's brokered route would dial the vendor host
// while the credential is keyed on the gateway.
func TestLocalEligibilityRefusesAGatewayRoute(t *testing.T) {
	p := LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{LLMUpstreams: map[string]string{"api.anthropic.com": "https://gw.corp.example/v1"}}}}
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LLMUpstreams" {
		t.Fatalf("refusal %v, want placement_credential on ProxyConfig.LLMUpstreams", r)
	}
	p.Spec.ProxyConfig.LLMUpstreams = nil
	if _, r := LocalEligibility(p); r != nil {
		t.Fatalf("a plan with no gateway route was refused: %v", r)
	}
}

// A local model server is never sent with a run to a local runner (#2957).
func TestLocalEligibilityRefusesALocalModelRoute(t *testing.T) {
	p := LocalPlan{Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{
		LocalModels: map[string]types.LocalModelSettings{"http://host.docker.internal:11434": {Models: []string{"qwen2.5:3b"}}}}}}
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.LocalModels" {
		t.Fatalf("refusal %v, want placement_credential on ProxyConfig.LocalModels", r)
	}
}

// laptopModelPlan is a local_model run's plan as dispatch writes it: both vendor routes on the
// server's base URL, and the server's allowlist, the laptop flag as given.
func laptopModelPlan(allow bool, owner types.RunnerOwnerKind) LocalPlan {
	const base = "http://host.docker.internal:11434"
	return LocalPlan{OwnerKind: owner, Spec: runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{
		LLMUpstreams: map[string]string{"api.anthropic.com": base, "api.openai.com": base},
		LocalModels:  map[string]types.LocalModelSettings{base: {Models: []string{"qwen2.5:3b"}, AllowOnLaptopRunners: allow}}}}}
}

// With allow_on_laptop_runners off, a local_model run is refused as before the flag existed (#2957): the
// same reason and fields, on a person's runner or the organisation's.
func TestLocalEligibilityLaptopModelFlagOffRefusalUnchanged(t *testing.T) {
	// The gateway refusal is the person-readable sentence on the same reason and field; vendors are the hosts it names.
	gatewayIs := func(r *Refusal, vendors string) bool {
		return r != nil && r.Reason == ReasonPlacementCredential && r.Field == "ProxyConfig.LLMUpstreams" && r.named &&
			strings.Contains(r.Sentence(), "("+vendors+")") && !strings.Contains(r.Sentence(), "ProxyConfig") &&
			strings.Contains(r.Sentence(), "remote-hosted runner")
	}
	both := "api.anthropic.com, api.openai.com"
	models := Refusal{Reason: ReasonPlacementCredential, Field: "ProxyConfig.LocalModels", Detail: "credential variant has no permitted local rule"}
	for _, owner := range []types.RunnerOwnerKind{types.RunnerOwnerPerson, types.RunnerOwnerOrg, ""} {
		p := laptopModelPlan(false, owner)
		if _, r := LocalEligibility(p); !gatewayIs(r, both) {
			t.Errorf("owner %q: refusal %+v, want the gateway sentence naming %s", owner, r, both)
		}
		p.Spec.ProxyConfig.LLMUpstreams = nil
		if _, r := LocalEligibility(p); r == nil || *r != models {
			t.Errorf("owner %q, no gateway table: refusal %+v, want %+v", owner, r, models)
		}
	}
	// On, the flag admits a person's runner only, and only that server's own entries.
	if _, r := LocalEligibility(laptopModelPlan(true, types.RunnerOwnerOrg)); !gatewayIs(r, both) {
		t.Errorf("an organisation's runner: refusal %+v, want the gateway sentence naming %s", r, both)
	}
	p := laptopModelPlan(true, types.RunnerOwnerPerson)
	p.Spec.ProxyConfig.LLMUpstreams["api.openai.com"] = "https://gw.corp.example/v1"
	if _, r := LocalEligibility(p); !gatewayIs(r, "api.openai.com") {
		t.Errorf("a gateway beside the laptop model: refusal %+v, want the gateway sentence naming only api.openai.com", r)
	}
	p = laptopModelPlan(true, types.RunnerOwnerPerson)
	p.Spec.ProxyConfig.LLMUpstreams = nil
	p.Spec.ProxyConfig.LocalModels["http://10.0.4.7:11434"] = types.LocalModelSettings{Models: []string{"m"}}
	if _, r := LocalEligibility(p); r == nil || *r != models {
		t.Errorf("a second, unflagged server: refusal %+v, want %+v", r, models)
	}
}

// With allow_on_laptop_runners on, a person's runner takes the run, and the laptop copy keeps the
// server's routes and allowlist for its proxy.
func TestLocalEligibilityAdmitsALaptopModelOnAPersonsRunner(t *testing.T) {
	out, r := LocalEligibility(laptopModelPlan(true, types.RunnerOwnerPerson))
	if r != nil {
		t.Fatalf("refused: %+v", r)
	}
	lm := out.ProxyConfig.LocalModels["http://host.docker.internal:11434"]
	if !lm.AllowOnLaptopRunners || len(lm.Models) != 1 || len(out.ProxyConfig.LLMUpstreams) != 2 {
		t.Fatalf("laptop copy %+v", out.ProxyConfig)
	}
}

func TestLocalEligibilityStripsOperatorConfigWithoutMutating(t *testing.T) {
	li := &types.LLMInspectionSpec{Mode: "block", WorkspaceSecretNames: []string{"operator-key"}, WorkspaceSecretValues: []string{"private"}, DetectSecretPatterns: true}
	p := LocalPlan{OrgConfigKeys: []string{"ORG_KEY"}, Spec: runner.SandboxSpec{Env: map[string]string{"ORG_KEY": "private", "OWN": "value"}, ProxyConfig: runner.ProxyConfig{Policy: types.RunPolicySpec{LLMInspection: li}, UpstreamProxyURL: "https://user:password@parent", TrustedCAPEM: "corporate", InternalHosts: []types.InternalHost{{HostSuffix: "corp"}}, MITMHosts: []string{"corp:443"}}}}
	out, r := LocalEligibility(p)
	if r != nil {
		t.Fatal(r)
	}
	if out.Env["ORG_KEY"] != "" || out.Env["OWN"] != "value" || out.ProxyConfig.UpstreamProxyURL != "" || out.ProxyConfig.TrustedCAPEM != "" || len(out.ProxyConfig.LLMUpstreams)+len(out.ProxyConfig.MITMHosts) != 0 || len(out.ProxyConfig.InternalHosts) != 1 || len(out.ProxyConfig.Policy.LLMInspection.WorkspaceSecretValues)+len(out.ProxyConfig.Policy.LLMInspection.WorkspaceSecretNames) != 0 {
		t.Fatalf("operator config leaked: %+v", out)
	}
	if p.Spec.Env["ORG_KEY"] != "private" || li.WorkspaceSecretValues[0] != "private" || p.Spec.ProxyConfig.UpstreamProxyURL == "" {
		t.Fatal("mutated admitted snapshot")
	}
	p.UpstreamProxySecretRef = "proxy-key"
	if _, r := LocalEligibility(p); r == nil || r.Field != "upstream_proxy_secret_ref" {
		t.Fatalf("secret ref escaped: %v", r)
	}
}

func TestLocalEligibilityTrustedAndP3RemainIndependentOfReportedConfinement(t *testing.T) {
	p := LocalPlan{TrustedOutput: true, Spec: runner.SandboxSpec{ConfinementClass: types.CC3}}
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementTrustedOutput {
		t.Fatalf("trusted output: %v", r)
	}
	p.TrustedOutput = false
	p.SelfDefinedComponents = []string{"my connector"}
	if _, r := LocalEligibility(p); r == nil || r.Reason != ReasonPlacementComponentSelfDefine {
		t.Fatalf("P3 default: %v", r)
	}
	p.LocalSelfDefinedComponents = true
	if _, r := LocalEligibility(p); r != nil {
		t.Fatal(r)
	}
	if EvidenceFor(Local) != EvidenceRunnerAsserted {
		t.Fatal("runner self-report promoted to attestation")
	}
}

func TestNestedSchemaDoesNotInheritExemptionAndBoundsDepth(t *testing.T) {
	type nested struct{ NewToken string }
	type config struct{ Hidden []map[string]*nested }
	got := nestedUnclassified(reflect.TypeFor[config](), "ProxyConfig.Policy.LLMInspection", 0)
	if len(got) == 0 || !strings.Contains(got[0], "LLMInspection") {
		t.Fatalf("new nested carrier admitted: %v", got)
	}
	if got := nestedUnclassified(reflect.TypeFor[types.LLMInspectionSpec](), "LLMInspection", 33); len(got) != 1 {
		t.Fatalf("depth cap=%v", got)
	}
}
