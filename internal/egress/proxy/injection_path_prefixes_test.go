// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/google/uuid"
)

// prefixGateway is a model provider's gateway host whose credential rule lists base_url's path
// (/inference) and one path prefix (/deployments).
const prefixGateway = "gw.prefix.test"

func prefixRuleInjector() *injector {
	return &injector{byHost: map[string]*injEntry{prefixGateway: {
		grantID: uuid.New(),
		header:  injectedHeader{name: "Authorization", value: "Bearer person-token"},
		rule: egress.InjectionRule{
			Host: prefixGateway, Header: "Authorization", Format: "Bearer %s",
			PathPrefixes: []string{"/inference", "/deployments"},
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

// The plain lane applies the same narrowing, and a host with no rule gets no credential at all.
func TestInjectorApply_PathPrefixes(t *testing.T) {
	for _, tc := range []struct {
		host, path, want string
	}{
		{prefixGateway, "/deployments/app", "Bearer person-token"},
		{prefixGateway, "/deploymentsX", ""},
		{prefixGateway, "/admin", ""},
		{"other.prefix.test", "/deployments/app", "Bearer the-sandboxs-own"}, // no rule: not this rule's host, untouched
	} {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+":8090"+tc.path, nil)
		req.Header.Set("Authorization", "Bearer the-sandboxs-own")
		prefixRuleInjector().apply(req, tc.host, 8090)
		if got := req.Header.Get("Authorization"); got != tc.want {
			t.Errorf("%s%s: Authorization = %q, want %q", tc.host, tc.path, got, tc.want)
		}
	}
}

// The brokered route asks with the upstream path (base_url's path joined to the rest), which lies
// under base_url's path, so the harness's own calls keep their credential.
func TestBrokeredPathUnderBaseURLKeepsTheCredential(t *testing.T) {
	inj := prefixRuleInjector()
	if !inj.allowsInjection(prefixGateway, http.MethodPost, "/"+joinLLMPath("/inference", "v1/messages"), "") {
		t.Error("the brokered route's path under base_url lost its credential")
	}
	if inj.allowsInjection(prefixGateway, http.MethodPost, "/"+joinLLMPath("", "v1/messages"), "") {
		t.Error("a path outside base_url's path and every prefix kept its credential")
	}
}

func TestConfigRefusesAMalformedInjectionPathPrefix(t *testing.T) {
	for _, bad := range []string{"", "/", "deployments", "/a/../b", "/a%2Fb", "/a/"} {
		c := Config{Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{bad}}}}}
		if err := c.validateInjectionPathPrefixes(); err == nil {
			t.Errorf("path_prefixes %q loaded without error", bad)
		}
	}
	ok := Config{Injection: []InjectionConfig{{InjectionRule: egress.InjectionRule{Host: prefixGateway, PathPrefixes: []string{"/inference", "/deployments"}}}}}
	if err := ok.validateInjectionPathPrefixes(); err != nil {
		t.Errorf("clean prefixes refused: %v", err)
	}
}
