// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// withheldAliasProxy is a run proxy whose provider grant was withheld: no injection rule, the alias still
// allowlisted, and alias_origins naming the gateway it is another name of. The run limits its models.
func withheldAliasProxy(t *testing.T, up *capturedUpstream) *Proxy {
	t.Helper()
	p, _ := aliasProxyWith(t, aliasRule(), nil, nil, func(o *Options) {
		o.Injector = &injector{byHost: map[string]*injEntry{}}
		o.AliasOrigins = compileAliasOrigins(nil, map[string]string{ahAlias: ahGW + ":443"})
		if up != nil {
			o.Dial = redirectDial(upstreamAddr(up.srv))
		}
	})
	allowed := []string{"big-1"}
	p.allowedModels = compileAllowedModels(&allowed, nil)
	return p
}

// A withheld grant leaves its alias a model host under the run's model limits, as its base host is: an
// unlisted model on either name is refused, a listed one passes, and an opaque tunnel to either is refused.
func TestAliasHost_WithheldGrantStillAModelHost(t *testing.T) {
	if p := withheldAliasProxy(t, nil); !p.isLLMHost(ahAlias) || !p.isLLMHost(ahGW) {
		t.Fatal("with the grant withheld, the alias or its base host is not a model host")
	}
	for _, name := range []string{ahAlias, ahGW} {
		up := captureUpstream(t, true, `{}`)
		rec := sendTerminated(withheldAliasProxy(t, up), name, 443, "/v1/messages", `{"model":"not-listed","messages":[]}`,
			http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer the-sandboxs-own"}})
		if rec.Code != http.StatusForbidden || up.reached {
			t.Errorf("%s, unlisted model: status %d reached %v, want refused", name, rec.Code, up.reached)
		}
		if name == ahAlias && strings.Contains(rec.Body.String(), ahAlias) {
			t.Errorf("refusal body %q shows the alias", rec.Body.String())
		}
		up = captureUpstream(t, true, `{"model":"big-1"}`)
		rec = sendTerminated(withheldAliasProxy(t, up), name, 443, "/v1/messages", `{"model":"big-1","messages":[]}`,
			http.Header{"Content-Type": {"application/json"}})
		if !up.reached || up.header.Get("Authorization") != "" {
			t.Errorf("%s, listed model: status %d reached %v auth %q, want it through with no credential", name, rec.Code, up.reached, up.header.Get("Authorization"))
		}
		rec = httptest.NewRecorder()
		withheldAliasProxy(t, nil).handleConnect(rec, httptest.NewRequest(http.MethodConnect, name+":443", nil))
		if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderReason) != ruleSourceAllowedModels {
			t.Errorf("%s opaque CONNECT: status %d reason %q, want the opaque model tunnel refusal", name, rec.Code, rec.Header().Get(egressHeaderReason))
		}
	}
}

// alias_origins is held to an alias rule's names, and no alias, in a rule or in alias_origins, is a gateway's own
// host: such a name would share the rule's credential and the gateway dial vet.
func TestConfig_AliasOriginsValidation(t *testing.T) {
	good := gatewayConfig(nil)
	good.AliasOrigins = map[string]string{ahAlias: ahGW + ":443"}
	if err := good.validateInjectionAliasHosts(); err != nil {
		t.Fatalf("a good alias_origins was refused: %v", err)
	}
	only := gatewayConfig(nil)
	only.Injection, only.AliasOrigins = nil, map[string]string{ahAlias: ahGW + ":443"}
	if err := only.validateInjectionAliasHosts(); err != nil {
		t.Fatalf("alias_origins without its rule (a withheld grant) was refused: %v", err)
	}
	const second = "gw2.corp.example"
	for name, c := range map[string]struct {
		origins map[string]string
		rule    func(*egress.InjectionRule)
		want    string
	}{
		"not a host name":        {map[string]string{"*.corp.example": ahGW + ":443"}, nil, `config: alias_origins: "*.corp.example" is not a host name`},
		"not normal form":        {map[string]string{"GW-Apps.corp.example": ahGW + ":443"}, nil, `config: alias_origins: "GW-Apps.corp.example" is not a host name`},
		"no port":                {map[string]string{ahAlias: ahGW}, nil, `maps to "` + ahGW + `", not host:port`},
		"port out of range":      {map[string]string{ahAlias: ahGW + ":70000"}, nil, "not host:port with a port from 1 to 65535"},
		"origin not a gateway":   {map[string]string{ahAlias: "other.corp.example:443"}, nil, "which is no https llm_upstreams entry's host and port"},
		"origin on another port": {map[string]string{ahAlias: ahGW + ":9443"}, nil, "which is no https llm_upstreams entry's host and port"},
		"alias is a gateway":     {map[string]string{second: ahGW + ":443"}, nil, `config: alias_origins: "` + second + `" is an llm_upstreams or model vendor's host`},
		"alias is a vendor":      {map[string]string{"api.anthropic.com": ahGW + ":443"}, nil, `config: alias_origins: "api.anthropic.com" is an llm_upstreams or model vendor's host`},
		"disagrees with a rule":  {map[string]string{ahAlias: ahGW + ":8443"}, nil, `has alias_origins "` + ahGW + `:8443", not this rule's host and port`},
		"rule alias is a gateway": {nil, func(r *egress.InjectionRule) { r.AliasHosts = []string{second} },
			`config: injection rule for "` + ahGW + `": alias_hosts[0] "` + second + `" is an llm_upstreams or model vendor's host`},
	} {
		c2 := gatewayConfig(c.rule)
		c2.LLMUpstreams["openai"] = "https://" + second + "/v1"
		c2.LLMUpstreams["gw-custom-port"] = "https://" + ahGW + ":8443/v1" // so only the rule disagrees with :8443
		c2.AliasOrigins = c.origins
		if err := c2.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if o := compileAliasOrigins(nil, map[string]string{ahAlias: ahGW + ":8443"}); o[ahAlias] != (aliasOrigin{host: ahGW, port: 8443}) {
		t.Errorf("compiled alias_origins = %+v", o)
	}
}

// A retained alias_origins entry, with no rule left to declare it, may not take a name another credential, door
// or gate owns; a declaring rule's own alias is allowed. The cap counts parsed endpoints, not their spelling.
func TestConfig_AliasOriginsOwnersAndCap(t *testing.T) {
	// withOwners adds an Azure DevOps grant, two via_org routes, a git_pat host and a repository the git broker
	// serves (git_grants is keyed by repository, so its owned host is github.com).
	withOwners := func(c *Config) {
		c.ADOGrant = &ADOGrantConfig{Hosts: []string{"ADO.corp.example"}}
		c.ViaOrgRoutes = []ViaOrgRoute{{GrantID: uuid.New(), Host: "other-route.corp.example"}, {GrantID: uuid.New(), Host: "route.corp.example."}}
		c.PATGrants = map[string]PATGrant{"gitlab.corp.example": {}}
		c.GitGrants = map[string]uuid.UUID{"acme/widgets": uuid.New()}
	}
	retained := func(alias string, mut func(*Config)) error {
		c := gatewayConfig(nil)
		c.Injection, c.AliasOrigins = nil, map[string]string{alias: ahGW + ":443"}
		if mut != nil {
			mut(c)
		}
		return c.validateInjectionAliasHosts()
	}
	for name, tc := range map[string]struct {
		alias string
		mut   func(*Config)
		want  string
	}{
		"kubectl door":      {"k8s.corp.example", func(c *Config) { c.KubeAPI = &KubeAPIGrant{Host: "k8s.corp.example"} }, "the kubectl door's host"},
		"GitHub door":       {"api.github.com", func(c *Config) { c.GitHubAPI = &GitHubAPIGrant{} }, "the GitHub CLI door's host"},
		"Azure login":       {AzureLoginHost, func(c *Config) { c.AzureARM = &AzureARMGrant{} }, "the Azure CLI sign-in host"},
		"Azure gate":        {"foundry.corp.example", func(c *Config) { c.AzureGates = []AzureGateConfig{{Host: "Foundry.corp.example."}} }, "azure_gates[0]'s host"},
		"Azure DevOps host": {"ado.corp.example", withOwners, "an Azure DevOps grant's host"},
		"via_org route":     {"route.corp.example", withOwners, "via_org_routes[1]'s host"},
		"git broker":        {"github.com", withOwners, "the git broker's host"},
		"pat_grants host":   {"gitlab.corp.example", withOwners, "a pat_grants host"},
		"another injection's primary": {"other.corp.example", func(c *Config) {
			c.Injection = []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: "other.corp.example", Header: "Authorization", SecretName: "k"}}}
		}, "injection[0]'s host"},
	} {
		if err := retained(tc.alias, tc.mut); err == nil || !strings.Contains(err.Error(), `alias_origins: "`+tc.alias+`" is `+tc.want) {
			t.Errorf("%s: err = %v, want it refused as %s", name, err, tc.want)
		}
	}
	for _, mut := range []func(*Config){nil, withOwners} {
		if err := retained("free.corp.example", mut); err != nil {
			t.Errorf("a retained alias no one else owns was refused: %v", err)
		}
	}
	declared := gatewayConfig(nil)
	declared.AliasOrigins = map[string]string{ahAlias: ahGW + ":443"}
	if err := declared.validateInjectionAliasHosts(); err != nil {
		t.Errorf("the declaring rule's own alias was refused: %v", err)
	}

	capped := gatewayConfig(nil)
	capped.Injection, capped.AliasOrigins = nil, map[string]string{}
	for _, a := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		capped.AliasOrigins[a+".corp.example"] = ahGW + ":443"
	}
	if err := capped.validateInjectionAliasHosts(); err != nil {
		t.Fatalf("eight alias hosts were refused: %v", err)
	}
	capped.AliasOrigins["i.corp.example"] = ahGW + ":0443"
	if err := capped.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), `more than 8 host names map to "`+ahGW+`:443"`) {
		t.Errorf("a ninth alias spelled :0443: err = %v, want the cap on the parsed endpoint", err)
	}
}

// An alias in a transport or TLS error is redacted whatever its case, and as an absolute name.
func TestAliasHost_RedactedInAnySpelling(t *testing.T) {
	p, _ := aliasProxy(t, nil, aliasRule(), nil, nil)
	for _, msg := range []string{
		"dial tcp: lookup GW-Apps.Corp.Example. on 10.0.0.2:53: no such host",
		"x509: certificate is valid for other.example, not gw-apps.corp.example.",
		"remote error from Gw-Apps.corp.EXAMPLE:443: handshake failure",
	} {
		got := p.redactErr(errors.New(msg))
		if strings.Contains(strings.ToLower(got), ahAlias) {
			t.Errorf("redactErr(%q) = %q, shows the alias", msg, got)
		}
	}
}

// The tunnel-limit answer never shows an alias to the sandbox.
func TestAliasHost_RedactedOnTunnelLimit(t *testing.T) {
	p, _ := aliasProxy(t, nil, aliasRule(), nil, nil)
	p.maxTunnels = 0
	for name, want := range map[string]string{ahAlias: redactedEndpoint, ahGW: ahGW} {
		rec := httptest.NewRecorder()
		if _, ok := p.takeTunnelSlot(rec, nil, name); ok {
			t.Fatalf("%s: a slot was taken past the cap", name)
		}
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(egressHeaderHost) != want {
			t.Errorf("%s: status %d host header %q, want 503 and %q", name, rec.Code, rec.Header().Get(egressHeaderHost), want)
		}
	}
}

// A rule's alias hosts and a gateway_identity route on the rule's host and port exclude each other: an alias
// call matches no route, so it would carry the credential with no run identity token.
func TestConfig_AliasHostsRefusedBesideGatewayIdentity(t *testing.T) {
	route := GatewayIdentityRoute{Host: ahGW, Port: 443, ProviderID: "p1", Audience: "aud"}
	declared := gatewayConfig(nil)
	declared.GatewayIdentity = []GatewayIdentityRoute{route}
	if err := declared.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), `injection rule for "`+ahGW+`": alias_hosts cannot be combined with a gateway_identity route`) {
		t.Errorf("declared alias beside a gateway route: err = %v, want it refused", err)
	}
	retained := gatewayConfig(nil)
	retained.Injection, retained.AliasOrigins = nil, map[string]string{ahAlias: ahGW + ":443"}
	retained.GatewayIdentity = []GatewayIdentityRoute{{Host: strings.ToUpper(ahGW) + ".", Port: 443, ProviderID: "p1", Audience: "aud"}}
	if err := retained.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), `alias_origins: "`+ahAlias+`" maps to "`+ahGW+`:443", which has a gateway_identity route`) {
		t.Errorf("retained alias beside a gateway route: err = %v, want it refused", err)
	}
	// A route on the alias name itself, at the alias's effective port (the rule's, or the origin's).
	aliasRoute := GatewayIdentityRoute{Host: ahAlias, Port: 443, ProviderID: "p2", Audience: "aud"}
	declaredAlias := gatewayConfig(nil)
	declaredAlias.GatewayIdentity = []GatewayIdentityRoute{aliasRoute}
	if err := declaredAlias.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), `alias_hosts[0] "`+ahAlias+`" has a gateway_identity route on its own host and port 443`) {
		t.Errorf("declared alias with its own gateway route: err = %v, want it refused", err)
	}
	retainedAlias := gatewayConfig(nil)
	retainedAlias.Injection, retainedAlias.AliasOrigins = nil, map[string]string{ahAlias: ahGW + ":443"}
	retainedAlias.GatewayIdentity = []GatewayIdentityRoute{{Host: strings.ToUpper(ahAlias) + ".", Port: 443, ProviderID: "p2", Audience: "aud"}}
	if err := retainedAlias.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), `alias_origins: "`+ahAlias+`" has a gateway_identity route on its own host and port 443`) {
		t.Errorf("retained alias with its own gateway route: err = %v, want it refused", err)
	}
	for name, c := range map[string]*Config{"declared": gatewayConfig(nil), "retained": retainedAlias} {
		c.GatewayIdentity = []GatewayIdentityRoute{{Host: ahAlias, Port: 8443, ProviderID: "p2", Audience: "aud"}}
		if err := c.validateInjectionAliasHosts(); err != nil {
			t.Errorf("%s alias with a gateway route on the same name at another port was refused: %v", name, err)
		}
	}
	if err := gatewayConfig(nil).validateInjectionAliasHosts(); err != nil {
		t.Errorf("an alias with no gateway route was refused: %v", err)
	}
	elsewhere := gatewayConfig(nil)
	elsewhere.GatewayIdentity = []GatewayIdentityRoute{{Host: ahGW, Port: 8443, ProviderID: "p1", Audience: "aud"}, {Host: "other.corp.example", Port: 443, ProviderID: "p2", Audience: "aud"}}
	if err := elsewhere.validateInjectionAliasHosts(); err != nil {
		t.Errorf("a gateway route on another port or host refused the alias: %v", err)
	}
	noAlias := gatewayConfig(func(r *egress.InjectionRule) { r.AliasHosts = nil })
	noAlias.GatewayIdentity = []GatewayIdentityRoute{route}
	if err := noAlias.validateInjectionAliasHosts(); err != nil {
		t.Errorf("a gateway route with no alias was refused: %v", err)
	}
}
