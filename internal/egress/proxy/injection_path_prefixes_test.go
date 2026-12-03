// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/google/uuid"
)

// prefixGateway is a model provider's gateway host whose credential rule lists base_url's path
// (/inference) and one path prefix (/deployments), bound to base_url's port, prefixPort.
const (
	prefixGateway = "gw.prefix.test"
	prefixPort    = 8090
)

func prefixRuleInjector() *injector {
	return &injector{byHost: map[string]*injEntry{prefixGateway: {
		grantID: uuid.New(),
		header:  injectedHeader{name: "Authorization", value: "Bearer person-token"},
		rule: egress.InjectionRule{
			Host: prefixGateway, Header: "Authorization", Format: "Bearer %s",
			PathPrefixes: []string{"/inference", "/deployments"}, Port: prefixPort,
		},
	}}}
}

// A direct call through a terminated tunnel to the gateway, re-originated over TLS, carries the person's
// credential under base_url's path or a prefix, on whole segments, and nowhere else on the host. A request outside is
// still forwarded, with the sandbox's own credential header stripped and none put in its place.
func TestMITMInjection_PathPrefixes(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/inference/v1/messages", "Bearer person-token"},
		{"/deployments/app/chat/completions", "Bearer person-token"},
		{"/deployments", "Bearer person-token"},
		{"/deploymentsX/app", ""},
		{"/deployments-old/app", ""},
		{"/admin", ""},
		{"/", ""},
		{"/other/deployments/app", ""},
		{"/deployments/../admin", ""},
		{"/deployments/%2e%2e/admin", ""},
		// One spelling only: a gateway that decodes an escaped delimiter, or drops a path parameter,
		// could route these somewhere the prefix does not name.
		{"/deployments%2F..%2Fadmin", ""},
		{"/deployments%2Fapp", ""},
		{"/deployments/app%5C..%5Cadmin", ""},
		{"/deployments;v=1/app", ""},
		{"/deployments/app;jsessionid=x", ""},
		{"/deployments/%3Bv/app", ""},
		{"/deployments//app", ""},
		// An escaped unreserved byte has one meaning, so it is matched decoded, as host rules match it.
		{"/deploy%6Dents/app", "Bearer person-token"},
		{"/deployments/a%20b", "Bearer person-token"},
		{"/deployments/a~b%7Ec", "Bearer person-token"},
		// A "%" left after one more decode is a delimiter to a gateway that decodes twice.
		{"/deployments%252F..%252Fadmin", ""},
		{"/deployments/app%255C..%255Cadmin", ""},
		{"/deployments/%252E%252E/admin", ""},
		{"/deployments/a%2525b", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var got string
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("Authorization")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer origin.Close()
			p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", upstreamAddr(origin), prefixRuleInjector(), testInsecureTLSConfig)
			p.mitmHosts = map[string]bool{prefixGateway: true}
			p.mitmPorts = map[string]int{prefixGateway: prefixPort}

			req := httptest.NewRequest(http.MethodPost, "https://"+prefixGateway+":8090"+tc.path, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer the-sandboxs-own")
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, req, prefixGateway, prefixPort)

			if got != tc.want {
				t.Errorf("the origin saw Authorization %q, want %q", got, tc.want)
			}
			if got == "Bearer the-sandboxs-own" {
				t.Error("the sandbox's own header reached the origin: the strip must run whatever the path")
			}
		})
	}
}

// The same tunnel re-originated in cleartext (an upstream the proxy reaches over plain HTTP) carries no
// credential on any path: TLS is judged on the proxy's own leg to the upstream, not the sandbox's.
func TestMITMInjection_PathPrefixesNeverToACleartextUpstream(t *testing.T) {
	var got string
	reached := false
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, reached = r.Header.Get("Authorization"), true
		_, _ = w.Write([]byte(`{}`))
	}))
	defer origin.Close()
	p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", upstreamAddr(origin), prefixRuleInjector(), nil)
	p.mitmHosts = map[string]bool{prefixGateway: true}
	p.mitmPorts = map[string]int{prefixGateway: prefixPort}
	p.mitmPlaintext = map[string]bool{plaintextKey(prefixGateway, prefixPort): true}
	req := httptest.NewRequest(http.MethodPost, "https://"+prefixGateway+":8090/deployments/app", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer the-sandboxs-own")
	p.serveMITMRequest(httptest.NewRecorder(), req, prefixGateway, prefixPort)
	if !reached || got != "" {
		t.Errorf("cleartext origin reached=%v saw Authorization %q, want it reached with none", reached, got)
	}
}

// The plain lane applies the same narrowing on a TLS leg the proxy runs, refuses the credential to a
// cleartext request whatever its path, and a host with no rule is left untouched.
func TestInjectorApply_PathPrefixes(t *testing.T) {
	for _, tc := range []struct {
		scheme, host, path, want string
	}{
		{"https", prefixGateway, "/deployments/app", "Bearer person-token"},
		{"https", prefixGateway, "/deploymentsX", ""},
		{"https", prefixGateway, "/admin", ""},
		{"https", prefixGateway, "/deployments%2F..%2Fadmin", ""},
		{"https", prefixGateway, "/deployments;v=1", ""},
		{"https", prefixGateway, "/deployments%252F..%252Fadmin", ""},
		{"https", prefixGateway, "/deployments/a%255Cb", ""},
		{"http", prefixGateway, "/deployments/app", ""},
		{"https", "other.prefix.test", "/deployments/app", "Bearer the-sandboxs-own"}, // no rule: not this rule's host, untouched
	} {
		req := httptest.NewRequest(http.MethodPost, tc.scheme+"://"+tc.host+":8090"+tc.path, nil)
		req.Header.Set("Authorization", "Bearer the-sandboxs-own")
		prefixRuleInjector().apply(req, tc.host, prefixPort)
		if got := req.Header.Get("Authorization"); got != tc.want {
			t.Errorf("%s://%s%s: Authorization = %q, want %q", tc.scheme, tc.host, tc.path, got, tc.want)
		}
	}
}

// The credential rides only to base_url's port. Another port of the same host that the run's egress
// admits gets the sandbox's header stripped and none put in its place; the configured port, the
// default 443 or a custom one, keeps it.
func TestPathPrefixRuleIsBoundToItsPort(t *testing.T) {
	for _, tc := range []struct {
		rulePort, port int
		want           bool
	}{
		{443, 443, true},
		{443, 8443, false},
		{prefixPort, prefixPort, true},
		{prefixPort, 443, false},
		{prefixPort, 9000, false},
	} {
		inj := prefixRuleInjector()
		inj.byHost[prefixGateway].rule.Port = tc.rulePort
		if got := inj.allowsInjection(prefixGateway, tc.port, true, http.MethodPost, "/deployments/app", "/deployments/app", ""); got != tc.want {
			t.Errorf("rule port %d, request port %d: allows = %v, want %v", tc.rulePort, tc.port, got, tc.want)
		}
	}
	// A rule with no prefix (every rule but a provider's with path_prefixes) carries no port, and is unchanged.
	unscoped := egress.InjectionRule{Host: prefixGateway}
	if !originAllows(unscoped, 9000, false, "/deployments%2Fx;y") {
		t.Error("a rule without prefixes was narrowed by port, TLS or path spelling")
	}
}

// The brokered route asks with the upstream path (base_url's path joined to the rest), which lies
// under base_url's path, so the harness's own calls keep their credential.
func TestBrokeredPathUnderBaseURLKeepsTheCredential(t *testing.T) {
	inj := prefixRuleInjector()
	under := "/" + joinLLMPath("/inference", "v1/messages")
	if !inj.allowsInjection(prefixGateway, prefixPort, true, http.MethodPost, under, under, "") {
		t.Error("the brokered route's path under base_url lost its credential")
	}
	if inj.allowsInjection(prefixGateway, prefixPort, true, http.MethodPost, "/"+joinLLMPath("", "v1/messages"), "/v1/messages", "") {
		t.Error("a path outside base_url's path and every prefix kept its credential")
	}
}

func TestConfigRefusesAMalformedInjectionPathPrefix(t *testing.T) {
	for _, bad := range []string{"", "/", "deployments", "/a/../b", "/a%2Fb", "/a/", "/a;v=1"} {
		c := Config{Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{bad}}}}}
		if err := c.validateInjectionPathPrefixes(); err == nil {
			t.Errorf("path_prefixes %q loaded without error", bad)
		}
	}
	for _, r := range []egress.InjectionRule{{Host: prefixGateway, Port: 443}, {Host: prefixGateway, PathPrefixes: []string{"/a"}, Port: 70000}, {Host: prefixGateway, PathPrefixes: []string{"/a"}}} {
		c := Config{Injection: []InjectionConfig{{InjectionRule: r}}}
		if err := c.validateInjectionPathPrefixes(); err == nil {
			t.Errorf("rule %+v loaded without error", r)
		}
	}
	ok := Config{Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{"/inference", "/deployments"}, Port: prefixPort}}}}
	if err := ok.validateInjectionPathPrefixes(); err != nil {
		t.Errorf("clean prefixes refused: %v", err)
	}
}

// The same checks run where a proxy loads its config, and a good rule's prefixes and port round-trip.
func TestLoadConfigBytes_InjectionPathPrefixes(t *testing.T) {
	load := func(r egress.InjectionRule) (*Config, error) {
		return LoadConfigBytes(baseConfigJSON(t, map[string]any{"injection": []InjectionConfig{{InjectionRule: r, GrantID: uuid.New()}}}))
	}
	good := egress.InjectionRule{Host: prefixGateway, SecretName: "k", PathPrefixes: []string{"/inference", "/deployments"}, Port: prefixPort}
	cfg, err := load(good)
	if err != nil {
		t.Fatalf("a good rule was refused: %v", err)
	}
	if got := cfg.Injection[0]; !slices.Equal(got.PathPrefixes, good.PathPrefixes) || got.Port != prefixPort {
		t.Fatalf("loaded rule = %+v, want its prefixes and port", got.InjectionRule)
	}
	for _, c := range []struct {
		prefixes []string
		port     int
		want     string
	}{
		{[]string{"/a/../b"}, 0, "path_prefixes[0]"},
		{[]string{"/a;v=1"}, 0, "path_prefixes[0]"},
		{nil, 443, "port 443: path_prefixes or alias_hosts, and a port"},
		{[]string{"/a"}, 70000, "port 70000"},
		{[]string{"/a"}, 0, "port 0: path_prefixes or alias_hosts, and a port"},
	} {
		r := egress.InjectionRule{Host: prefixGateway, SecretName: "k", PathPrefixes: c.prefixes, Port: c.port}
		if _, err := load(r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("rule %+v: load error %v, want one naming %q", r, err, c.want)
		}
	}
}

// originAllows over every input it reads: whether the rule has prefixes, the proxy's leg to the upstream,
// the request port against the rule's, and the wire path's form.
func TestOriginAllowsValueTable(t *testing.T) {
	prefixed := egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{"/inference", "/deployments"}, Port: 443}
	unbound := egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{"/deployments"}} // refused at load; never carries it
	plain := egress.InjectionRule{Host: prefixGateway}
	for _, c := range []struct {
		name string
		rule egress.InjectionRule
		port int
		tls  bool
		path string
		want bool
	}{
		{"prefixed, tls, its port, under a prefix", prefixed, 443, true, "/deployments/app", true},
		{"prefixed, tls, its port, base_url's path", prefixed, 443, true, "/inference/v1/messages", true},
		{"prefixed, tls, its port, an unreserved escape", prefixed, 443, true, "/deploy%6Dents/app", true},
		{"prefixed, tls, its port, an escaped space", prefixed, 443, true, "/deployments/a%20b", true},
		{"prefixed, tls, its port, outside every prefix", prefixed, 443, true, "/admin", false},
		{"prefixed, tls, its port, a sibling name", prefixed, 443, true, "/deploymentsX", false},
		{"prefixed, tls, another port", prefixed, 8443, true, "/deployments/app", false},
		{"prefixed, cleartext, its port", prefixed, 443, false, "/deployments/app", false},
		{"prefixed, encoded slash", prefixed, 443, true, "/deployments%2F..%2Fadmin", false},
		{"prefixed, encoded backslash", prefixed, 443, true, "/deployments/a%5Cb", false},
		{"prefixed, encoded dots", prefixed, 443, true, "/deployments/%2e%2e/admin", false},
		{"prefixed, a parameter", prefixed, 443, true, "/deployments;v=1/app", false},
		{"prefixed, an empty segment", prefixed, 443, true, "/deployments//app", false},
		{"prefixed, double-encoded slash", prefixed, 443, true, "/deployments%252Fadmin", false},
		{"prefixed, double-encoded backslash", prefixed, 443, true, "/deployments/a%255Cb", false},
		{"prefixed, double-encoded dots", prefixed, 443, true, "/deployments/%252e%252e/admin", false},
		{"prefixes with no port", unbound, 443, true, "/deployments/app", false},
		{"no prefixes, any port, cleartext, any spelling", plain, 9000, false, "/x%2F;y", true},
	} {
		if got := originAllows(c.rule, c.port, c.tls, c.path); got != c.want {
			t.Errorf("%s: originAllows = %v, want %v", c.name, got, c.want)
		}
	}
}

// Every byte a prefix may hold is spelled the same once a lane escapes the path and the proxy normalises
// it, so an accepted prefix always matches its own path; a refused one (non-ASCII here) would not.
func TestAcceptedPrefixSurvivesTheDataPlaneSpelling(t *testing.T) {
	for _, pre := range []string{"/deployments", "/a/b-c_d.e~f", "/a:b@c,d+e=f$g&h"} {
		if why := egress.PathPrefixRefusal(pre); why != "" {
			t.Fatalf("%q refused: %s", pre, why)
		}
		wire := (&url.URL{Path: pre + "/x"}).EscapedPath()
		if !originAllows(egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{pre}, Port: 443}, 443, true, wire) {
			t.Errorf("prefix %q does not match its own path spelled %q", pre, wire)
		}
	}
	if egress.PathPrefixRefusal("/déployments") == "" {
		t.Error("a non-ASCII prefix was accepted, though the proxy compares it percent-escaped")
	}
}

// The brokered /wardyn/llm route, end to end through ServeHTTP: it judges the path it forwards (base_url's
// path joined to the rest, re-escaped) on its own leg to the gateway, against the rule's port. Every call
// reaches the gateway; only the credential is withheld.
func TestBrokeredRoute_PathPrefixes(t *testing.T) {
	const token = "Bearer person-token"
	for _, c := range []struct {
		name      string
		tlsUp     bool // the gateway serves TLS; false is a cleartext upstream
		base      string
		rulePort  int
		path      string
		wantToken bool
	}{
		{"under base_url's path", true, "https://" + prefixGateway + "/inference", 443, "v1/messages", true},
		{"an escaped space", true, "https://" + prefixGateway + "/inference", 443, "v1/a%20b", true},
		// The route decodes once and forwards that path re-escaped, so the gateway reads the same /a/b judged.
		{"an escaped slash, forwarded decoded", true, "https://" + prefixGateway + "/inference", 443, "v1/a%2Fb", true},
		{"a double-escaped slash", true, "https://" + prefixGateway + "/inference", 443, "v1/a%252Fb", false},
		{"double-escaped dots", true, "https://" + prefixGateway + "/inference", 443, "v1/%252e%252e/admin", false},
		{"a double-escaped backslash", true, "https://" + prefixGateway + "/inference", 443, "v1/a%255Cb", false},
		{"an escaped percent", true, "https://" + prefixGateway + "/inference", 443, "v1/a%2525b", false},
		// Decoded once, this is "a%41b", which the route re-escapes before judging: judged decoded instead, it
		// would read as "aAb" and carry the credential to a gateway that sees "%41".
		{"an escaped percent before hex digits", true, "https://" + prefixGateway + "/inference", 443, "v1/a%2541b", false},
		{"a parameter", true, "https://" + prefixGateway + "/inference", 443, "v1/messages;x=1", false},
		{"an escaped semicolon", true, "https://" + prefixGateway + "/inference", 443, "v1/a%3Bb", false},
		{"a cleartext upstream", false, "https://" + prefixGateway + "/inference", 443, "v1/messages", false},
		{"a gateway port the rule does not name", true, "https://" + prefixGateway + ":8443/inference", 443, "v1/messages", false},
		{"the rule's own custom port", true, "https://" + prefixGateway + ":8443/inference", 8443, "v1/messages", true},
		{"a rule with prefixes and no port", true, "https://" + prefixGateway + "/inference", 0, "v1/messages", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			gw := captureUpstream(t, c.tlsUp, `{"ok":true}`)
			inj := prefixRuleInjector()
			inj.byHost[prefixGateway].rule.Port = c.rulePort
			p, _ := gatewayProxy(t, c.base, fakeResolver{m: map[string][]net.IP{prefixGateway: ips("10.40.1.5")}}, upstreamAddr(gw.srv), inj)
			if !c.tlsUp {
				p.mitmPlaintext = map[string]bool{plaintextKey(prefixGateway, 443): true}
			}
			req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+c.path, strings.NewReader(`{"hi":1}`))
			req.Header.Set("Authorization", "Bearer SANDBOX")
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			got := ""
			if gw.header != nil {
				got = gw.header.Get("Authorization")
			}
			if !gw.reached || got == "Bearer SANDBOX" || (got == token) != c.wantToken {
				t.Errorf("code %d reached=%v Authorization %q, want the call forwarded with the credential %v", rec.Code, gw.reached, got, c.wantToken)
			}
		})
	}
}

// A prefixed custom endpoint whose harness path the write accepts (base_url /inference + the harness path):
// an ordinary listed model call on the brokered route, the app's base URL form, reaches the gateway at the
// path the proxy builds, with the person's credential, and the sandbox's own is gone. An escape that only
// spells its own byte is sent decoded (%41) or re-escaped (a non-ASCII name), and still carries it.
func TestBrokeredRoute_PathPrefixesWithAHarnessPath(t *testing.T) {
	for harnessPath, wantPath := range map[string]string{
		"/anthropic": "/inference/anthropic/v1/messages",
		"/tenant%41": "/inference/tenantA/v1/messages",
		"/caf\u00e9": "/inference/caf\u00e9/v1/messages",
	} {
		t.Run(harnessPath, func(t *testing.T) {
			gw := captureUpstream(t, true, `{"ok":true}`)
			inj := prefixRuleInjector()
			inj.byHost[prefixGateway].rule.Port = 443 // base_url's port
			p, _ := gatewayProxy(t, "https://"+prefixGateway+"/inference"+harnessPath, fakeResolver{m: map[string][]net.IP{prefixGateway: ips("10.40.1.5")}}, upstreamAddr(gw.srv), inj)
			p.allowedModels = modelSet([]string{"corp-model-5"})
			req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"v1/messages", strings.NewReader(`{"model":"corp-model-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer SANDBOX")
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			got := ""
			if gw.header != nil {
				got = gw.header.Get("Authorization")
			}
			if rec.Code != http.StatusOK || !gw.reached || gw.path != wantPath || got != "Bearer person-token" {
				t.Errorf("code %d reached=%v path %q Authorization %q, want 200 at %s with the person's credential", rec.Code, gw.reached, gw.path, got, wantPath)
			}
		})
	}
}

// The same brokered route with the provider's own model list: the list is keyed by the gateway's scheme, host and port
// as dispatch keys it (providerModelKey) (not by p.allowedModels), a listed model keeps the prefix rule's credential and path, and
// an unlisted one is refused by the provider's list with the gateway never reached.
func TestBrokeredRoute_PathPrefixesWithAProviderModelList(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		wantCode    int
		wantReached bool
	}{
		{"a listed model", "corp-model-5", http.StatusOK, true},
		{"an unlisted model", "corp-model-9", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := captureUpstream(t, true, `{"ok":true}`)
			inj := prefixRuleInjector()
			inj.byHost[prefixGateway].rule.Port = 443 // base_url's port
			p, _ := gatewayProxy(t, "https://"+prefixGateway+"/inference/anthropic", fakeResolver{m: map[string][]net.IP{prefixGateway: ips("10.40.1.5")}}, upstreamAddr(gw.srv), inj)
			p.providerModels = compileProviderModels(map[string][]string{"https://" + prefixGateway + ":443": {"corp-model-5"}})
			req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"v1/messages", strings.NewReader(`{"model":"`+tc.model+`","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer SANDBOX")
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode || gw.reached != tc.wantReached {
				t.Fatalf("code %d reached=%v, want %d reached=%v: %s", rec.Code, gw.reached, tc.wantCode, tc.wantReached, rec.Body.String())
			}
			if !tc.wantReached {
				if !strings.Contains(rec.Body.String(), ruleSourceProviderModels) {
					t.Errorf("body %q, want the %s refusal", rec.Body.String(), ruleSourceProviderModels)
				}
				return
			}
			got := ""
			if gw.header != nil {
				got = gw.header.Get("Authorization")
			}
			if gw.path != "/inference/anthropic/v1/messages" || got != "Bearer person-token" {
				t.Errorf("path %q Authorization %q, want /inference/anthropic/v1/messages with the person's credential", gw.path, got)
			}
		})
	}
}
