// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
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

// A direct call through a terminated tunnel to the gateway carries the person's credential under
// base_url's path or a prefix, on whole segments, and nowhere else on the host. A request outside is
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
	} {
		t.Run(tc.path, func(t *testing.T) {
			var got string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("Authorization")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer origin.Close()
			p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", upstreamAddr(origin), prefixRuleInjector(), nil)
			p.mitmHosts = map[string]bool{prefixGateway: true}
			p.mitmPorts = map[string]int{prefixGateway: 8090}
			p.mitmPlaintext = map[string]bool{plaintextKey(prefixGateway, 8090): true}

			req := httptest.NewRequest(http.MethodPost, "https://"+prefixGateway+":8090"+tc.path, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer the-sandboxs-own")
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, req, prefixGateway, 8090)

			if got != tc.want {
				t.Errorf("the origin saw Authorization %q, want %q", got, tc.want)
			}
			if got == "Bearer the-sandboxs-own" {
				t.Error("the sandbox's own header reached the origin: the strip must run whatever the path")
			}
		})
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
	for _, r := range []egress.InjectionRule{{Host: prefixGateway, Port: 443}, {Host: prefixGateway, PathPrefixes: []string{"/a"}, Port: 70000}} {
		c := Config{Injection: []InjectionConfig{{InjectionRule: r}}}
		if err := c.validateInjectionPathPrefixes(); err == nil {
			t.Errorf("rule %+v loaded without error", r)
		}
	}
	ok := Config{Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{"/inference", "/deployments"}}}}}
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
		{nil, 443, "port 443 needs path_prefixes"},
		{[]string{"/a"}, 70000, "port 70000"},
	} {
		r := egress.InjectionRule{Host: prefixGateway, SecretName: "k", PathPrefixes: c.prefixes, Port: c.port}
		if _, err := load(r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("rule %+v: load error %v, want one naming %q", r, err, c.want)
		}
	}
}
