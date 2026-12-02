// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The alias in the redaction tests: a name that must never reach the sandbox.
const ahSecretAlias = "llm-apps.svc.corp.internal"

func redactionRule() egress.InjectionRule {
	r := aliasRule()
	r.AliasHosts = []string{ahSecretAlias}
	return r
}

// A shaped deny on the alias shows the vendor front and never the alias; the decision row keeps the alias.
func TestAliasHost_RedactedOnShapedDeny(t *testing.T) {
	p, buf := aliasProxyWith(t, redactionRule(), nil, nil, func(o *Options) {
		o.Policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{ahGW, ahSecretAlias}, AllowedMethods: []string{http.MethodGet}})
	})
	rec := sendTerminated(p, ahSecretAlias, 443, "/v1/messages", `{}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d body %q, want the method refusal", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), ahSecretAlias) {
		t.Errorf("body %q shows the alias", rec.Body.String())
	}
	if got := rec.Header().Get(egressHeaderHost); got != anthropicHost {
		t.Errorf("X-Wardyn-Host = %q, want the vendor front %q", got, anthropicHost)
	}
	if d := lastDecision(t, buf); d.Request.Host != ahSecretAlias {
		t.Errorf("decision row host = %q, want the alias", d.Request.Host)
	}
}

// An upstream failure on the alias (a certificate for another name, a refused connection) hides the alias and
// the certificate's names from the sandbox; the decision row keeps the alias.
func TestAliasHost_RedactedOnUpstreamFailure(t *testing.T) {
	t.Run("certificate for another name", func(t *testing.T) {
		up := captureUpstream(t, true, `{}`)
		roots := x509.NewCertPool()
		roots.AddCert(up.srv.Certificate())
		p, buf := aliasProxyWith(t, redactionRule(), nil, nil, func(o *Options) {
			o.Dial = redirectDial(upstreamAddr(up.srv))
			o.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12} // trusted, but named for neither host
		})
		rec := sendTerminated(p, ahSecretAlias, 443, "/v1/messages", `{}`, nil)
		body := rec.Body.String()
		if rec.Code < 400 || strings.Contains(body, ahSecretAlias) || strings.Contains(body, "example.com") {
			t.Errorf("status %d body %q, want a failure naming neither the alias nor the certificate", rec.Code, body)
		}
		d := lastDecision(t, buf)
		if d.Request.Host != ahSecretAlias || strings.Contains(d.Cause, ahSecretAlias) {
			t.Errorf("decision host %q cause %q, want the alias as host and a redacted cause", d.Request.Host, d.Cause)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		p, buf := aliasProxyWith(t, redactionRule(), nil, nil, func(o *Options) {
			o.Dial = func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("dial tcp " + ahSecretAlias + ":443: connect: connection refused")
			}
		})
		rec := sendTerminated(p, ahSecretAlias, 443, "/v1/messages", `{}`, nil)
		if rec.Code < 400 || strings.Contains(rec.Body.String(), ahSecretAlias) {
			t.Errorf("status %d body %q, want a failure without the alias", rec.Code, rec.Body.String())
		}
		d := lastDecision(t, buf)
		if d.Request.Host != ahSecretAlias || strings.Contains(d.Cause, ahSecretAlias) {
			t.Errorf("decision host %q cause %q, want the alias as host and a redacted cause", d.Request.Host, d.Cause)
		}
	})
}

// The plain answers (policy deny, opaque provider tunnel refusal, require-TLS refusal) show <redacted> for the
// alias in header and body, while base_url's host keeps today's text.
func TestAliasHost_RedactedOnPlainAnswers(t *testing.T) {
	p, _ := aliasProxy(t, nil, redactionRule(), nil, nil)
	for host, want := range map[string]string{ahSecretAlias: redactedEndpoint, ahGW: ahGW} {
		rec := httptest.NewRecorder()
		p.writeEgressDeny(rec, host, 443, &egress.DecisionLog{Decision: egress.Deny, RuleSource: "policy:default-deny"}, false)
		checkPlainHost(t, "policy deny", host, want, rec)

		p.providerModels = compileProviderModels(map[string][]string{"https://" + ahGW + ":443": {"big-1"}})
		rec = httptest.NewRecorder()
		if !p.refuseOpaqueProviderTunnel(rec, httptest.NewRequest(http.MethodConnect, host+":443", nil), host, 443) {
			t.Fatalf("%s: the opaque provider tunnel was not refused", host)
		}
		checkPlainHost(t, "opaque provider tunnel", host, want, rec)

		rec = httptest.NewRecorder()
		p.ServeHTTP(rec, mustAbsReq(t, http.MethodPost, "http://"+host+"/v1/messages", `{}`))
		if rec.Header().Get(egressHeaderHost) != want || !strings.Contains(rec.Body.String(), "credential injection for "+want+" requires TLS") {
			t.Errorf("require-tls %s: header %q body %q, want %q", host, rec.Header().Get(egressHeaderHost), rec.Body.String(), want)
		}
		if want == redactedEndpoint && strings.Contains(rec.Body.String(), host) {
			t.Errorf("require-tls body %q shows the alias", rec.Body.String())
		}
	}
}

func checkPlainHost(t *testing.T, what, host, want string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get(egressHeaderHost); got != want {
		t.Errorf("%s %s: X-Wardyn-Host = %q, want %q", what, host, got, want)
	}
	var body map[string]map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["wardyn"]["host"] != want {
		t.Errorf("%s %s: body %q (%v), want host %q", what, host, rec.Body.String(), err, want)
	}
	if want == redactedEndpoint && strings.Contains(rec.Body.String(), host) {
		t.Errorf("%s: body %q shows the alias", what, rec.Body.String())
	}
}

// gatewayConfig is a config whose rule on ahGW, an llm_upstreams host, lists the alias.
func gatewayConfig(mut func(*egress.InjectionRule)) *Config {
	r := aliasRule()
	if mut != nil {
		mut(&r)
	}
	return &Config{LLMUpstreams: map[string]string{anthropicHost: "https://" + ahGW + "/v1"},
		Injection: []InjectionConfig{{InjectionRule: r, GrantID: uuid.New()}}}
}

func TestConfig_InjectionAliasHostsValidation(t *testing.T) {
	if err := gatewayConfig(nil).validateInjectionAliasHosts(); err != nil {
		t.Fatalf("a good rule was refused: %v", err)
	}
	pre := `config: injection rule for "` + ahGW + `": `
	for name, c := range map[string]struct {
		mut  func(*egress.InjectionRule)
		want string
	}{
		"wildcard":        {func(r *egress.InjectionRule) { r.AliasHosts = []string{"*.corp.example"} }, pre + `alias_hosts[0] "*.corp.example" is not a host name`},
		"own host":        {func(r *egress.InjectionRule) { r.AliasHosts = []string{ahGW} }, pre + `alias_hosts[0] "` + ahGW + `" is its own host or listed twice`},
		"twice":           {func(r *egress.InjectionRule) { r.AliasHosts = []string{ahAlias, ahAlias} }, pre + `alias_hosts[1] "` + ahAlias + `" is its own host or listed twice`},
		"no port":         {func(r *egress.InjectionRule) { r.Port = 0 }, pre + "alias_hosts needs require_tls and a port from 1 to 65535"},
		"no require_tls":  {func(r *egress.InjectionRule) { r.RequireTLS = false }, pre + "alias_hosts needs require_tls and a port from 1 to 65535"},
		"not a gateway":   {func(r *egress.InjectionRule) { r.Host = "other.corp.example" }, `config: injection rule for "other.corp.example": alias_hosts needs an https llm_upstreams entry on the rule's host and port 443`},
		"mismatched port": {func(r *egress.InjectionRule) { r.Port = 8443 }, pre + "alias_hosts needs an https llm_upstreams entry on the rule's host and port 8443"},
		"vendor alias":    {func(r *egress.InjectionRule) { r.AliasHosts = []string{"api.openai.com"} }, pre + `alias_hosts[0] "api.openai.com" is an llm_upstreams or model vendor's host`},
		"past the cap": {func(r *egress.InjectionRule) {
			r.AliasHosts = []string{"a.corp.example", "b.corp.example", "c.corp.example", "d.corp.example", "e.corp.example", "f.corp.example", "g.corp.example", "h.corp.example", "i.corp.example"}
		}, pre + "alias_hosts: 9 host names, at most 8"},
		"placeholder":      {func(r *egress.InjectionRule) { r.Placeholder = "ph" }, pre + "alias_hosts cannot be combined with placeholder, pin_path, pin_query or pin_routes"},
		"pin_routes":       {func(r *egress.InjectionRule) { r.PinRoutes = []egress.PinRoute{{Method: "GET", Path: "/x"}} }, pre + "alias_hosts cannot be combined with placeholder, pin_path, pin_query or pin_routes"},
		"ado":              {func(r *egress.InjectionRule) { r.SecretName = types.ADOEntraAccessTokenSecret }, pre + "alias_hosts cannot carry an Azure DevOps or CLI sign-in"},
		"cli sign-in":      {func(r *egress.InjectionRule) { r.SecretName = types.CLISecretPrefix + "x" }, pre + "alias_hosts cannot carry an Azure DevOps or CLI sign-in"},
		"ip literal alias": {func(r *egress.InjectionRule) { r.AliasHosts = []string{"10.0.0.1"} }, pre + `alias_hosts[0] "10.0.0.1" is not a host name`},
	} {
		if err := gatewayConfig(c.mut).validateInjectionAliasHosts(); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// The rule's credential rides TLS on its port, so the gateway must be served over https on exactly that port.
	plain := gatewayConfig(nil)
	plain.LLMUpstreams[anthropicHost] = "http://" + ahGW + "/v1"
	if err := plain.validateInjectionAliasHosts(); err == nil || !strings.Contains(err.Error(), "needs an https llm_upstreams entry on the rule's host and port 443") {
		t.Errorf("a cleartext gateway: err = %v", err)
	}
	custom := gatewayConfig(func(r *egress.InjectionRule) { r.Port = 8443 })
	custom.LLMUpstreams[anthropicHost] = "https://" + ahGW + ":8443/v1"
	if err := custom.validateInjectionAliasHosts(); err != nil {
		t.Errorf("a gateway on its own https port was refused: %v", err)
	}
}

// A port without path prefixes is a rule's only with alias hosts.
func TestConfig_PortWithoutPrefixesNeedsAliases(t *testing.T) {
	if err := gatewayConfig(nil).validateInjectionPathPrefixes(); err != nil {
		t.Fatalf("a port beside alias hosts was refused: %v", err)
	}
	err := gatewayConfig(func(r *egress.InjectionRule) { r.AliasHosts = nil }).validateInjectionPathPrefixes()
	if want := `config: injection rule for "` + ahGW + `": port 443: path_prefixes or alias_hosts, and a port from 1 to 65535, go together`; err == nil || err.Error() != want {
		t.Fatalf("a port alone: err = %v, want %q", err, want)
	}
}

// An alias meets every door's one-credential-per-host refusal, as its rule's host does.
func TestConfig_AliasHostMeetsDoorCollisions(t *testing.T) {
	withAlias := func(c *Config, alias string) *Config {
		r := aliasRule()
		r.AliasHosts = []string{alias}
		c.Injection = append(c.Injection, InjectionConfig{InjectionRule: r, GrantID: uuid.New()})
		return c
	}
	grant := uuid.New()
	certPEM, keyPEM := genTestCA(t)
	for name, c := range map[string]struct {
		cfg   *Config
		check func(*Config) error
	}{
		"github cli door": {withAlias(&Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key",
			GitHubAPI: &GitHubAPIGrant{Grants: map[string]uuid.UUID{"acme": uuid.New()}}}, "api.github.com"), (*Config).validateTerminatedGates},
		"aws_sigv4": {withAlias(&Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key", AWSSigV4: &AWSSigV4Config{
			GrantID: uuid.New(), PortalHost: sigv4Portal, AccountID: sigv4Account, RoleName: sigv4Role, Hosts: []string{sigv4Bedrock, sigv4S3}}}, sigv4S3), (*Config).validateAWSSigV4},
		"aws_sigv4 gateway": {withAlias(sgwGoodConfig(), sgwHost), (*Config).validateAWSSigV4Gateways},
		"mcp": {withAlias(&Config{MCPServers: []MCPServerConfig{{Key: "linear", URL: "https://mcp.linear.test/mcp", GrantID: &grant}}}, "mcp.linear.test"),
			(*Config).validateMCP},
		"azure gate": {withAlias(&Config{MITMCACertPEM: string(certPEM), MITMCAKeyPEM: string(keyPEM),
			AzureGates: []AzureGateConfig{{Host: azHost, Route: types.AzureRouteAnthropic, Models: []string{azMain}}}}, azHost), (*Config).validateAzureGates},
		"kube api door": {withAlias(&Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key",
			KubeAPI: &KubeAPIGrant{Host: "k8s.example.com", Port: 6443, Namespaces: []string{"team-a"}}}, "k8s.example.com"), (*Config).validateKubeAPI},
		"azure arm door": {withAlias(&Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key",
			AzureARM: &AzureARMGrant{TenantID: armTenant, Subscriptions: []string{armSub}}}, armscope.Host), (*Config).validateAzureARM},
		"azure login host": {withAlias(&Config{MITMCACertPEM: "cert", MITMCAKeyPEM: "key",
			AzureARM: &AzureARMGrant{TenantID: armTenant, Subscriptions: []string{armSub}}}, AzureLoginHost), (*Config).validateAzureARM},
	} {
		err := c.check(c.cfg)
		if err == nil {
			t.Errorf("%s: an alias on the door's host was accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "credential") && !strings.Contains(err.Error(), "must set require_tls and pin_routes") {
			t.Errorf("%s: err = %v, want a one-credential refusal", name, err)
		}
	}
}

// One rule per host: an alias that is another rule's host fails startup, and so does an alias outside the
// exact allowlist.
func TestAliasHost_CollidesWithAnotherRule(t *testing.T) {
	cp, _ := countingMint(t, false)
	pol := CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{ahGW, ahAlias}})
	other := egress.InjectionRule{Host: ahAlias, Header: "Authorization", Format: "Bearer %s", SecretName: "other"}
	_, err := buildInjector(context.Background(), cp.URL, newTokenSource("tok"), pol, []InjectionConfig{
		{InjectionRule: other, GrantID: uuid.New()}, {InjectionRule: aliasRule(), GrantID: uuid.New()}}, cp.Client())
	if want := `injection rule host "` + ahAlias + `" has more than one rule; a host carries one credential`; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestAliasHost_NotAllowlistedFailsStartup(t *testing.T) {
	cp, _ := countingMint(t, false)
	pol := CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{ahGW}})
	_, err := buildInjector(context.Background(), cp.URL, newTokenSource("tok"), pol, []InjectionConfig{{InjectionRule: aliasRule(), GrantID: uuid.New()}}, cp.Client())
	if want := `injection rule alias host "` + ahAlias + `" is not in the exact allowlist`; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}
