// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A model provider's gateway (base_url's host) and one alias host of it.
const (
	ahGW    = "gw.corp.example"
	ahAlias = "gw-apps.corp.example"
)

// aliasRule is the provider grant's rule as dispatch authors it: the alias, base_url's port and TLS.
func aliasRule(prefixes ...string) egress.InjectionRule {
	return egress.InjectionRule{Host: ahGW, Header: "Authorization", Format: "Bearer %s", SecretName: "provider-key",
		AliasHosts: []string{ahAlias}, Port: 443, RequireTLS: true, PathPrefixes: prefixes}
}

// aliasInj files one static entry under every name of the rule, the same pointer, as buildInjectorFor does.
func aliasInj(rule egress.InjectionRule) *injector {
	e := &injEntry{grantID: uuid.New(), header: injectedHeader{name: "Authorization", value: "Bearer person-token"},
		requireTLS: rule.RequireTLS, rule: rule}
	inj := &injector{byHost: map[string]*injEntry{}}
	for _, h := range rule.Hosts() {
		inj.byHost[h] = e
	}
	return inj
}

// aliasProxyWith is a run proxy whose Anthropic gateway is ahGW (or upstreams), with the rule's injector and
// alias origins, every name allowlisted and resolving to a public address, and no network: a dial fails unless
// mut sets one.
func aliasProxyWith(t *testing.T, rule egress.InjectionRule, upstreams map[string]string, extra map[string]map[string]string, mut func(*Options)) (*Proxy, *bytes.Buffer) {
	t.Helper()
	inj := aliasInj(rule)
	inj.setLLMHeaders(extra)
	if upstreams == nil {
		upstreams = map[string]string{anthropicHost: "https://" + ahGW + "/v1"}
	}
	hosts := append(rule.Hosts(), "other.corp.example")
	addrs := map[string][]net.IP{}
	for i, h := range hosts {
		addrs[h] = ips("93.184.216." + strconv.Itoa(10+i))
	}
	buf := &bytes.Buffer{}
	o := Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(types.RunPolicySpec{AllowedDomains: hosts}),
		Sink:            &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Resolver:        fakeResolver{m: addrs},
		Injector:        inj,
		TLSClientConfig: testInsecureTLSConfig,
		LLMUpstreams:    upstreams,
		AliasOrigins:    compileAliasOrigins([]InjectionConfig{{InjectionRule: rule}}, nil),
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("no network in this test")
		},
	}
	if mut != nil {
		mut(&o)
	}
	return newProxy(o), buf
}

// aliasProxy is aliasProxyWith dialling every request to up, when there is one.
func aliasProxy(t *testing.T, up *capturedUpstream, rule egress.InjectionRule, upstreams map[string]string, extra map[string]map[string]string) (*Proxy, *bytes.Buffer) {
	t.Helper()
	return aliasProxyWith(t, rule, upstreams, extra, func(o *Options) {
		if up != nil {
			o.Dial = redirectDial(upstreamAddr(up.srv))
		}
	})
}

// sendTerminated sends one request inside a terminated tunnel to host:port, re-originated over TLS.
func sendTerminated(p *Proxy, host string, port int, path, body string, h http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "https://"+net.JoinHostPort(host, strconv.Itoa(port))+path, strings.NewReader(body))
	for k, v := range h {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	p.serveMITMRequest(rec, req, host, port)
	return rec
}

// countingMint is a control plane that counts resolves and answers each with the call's number in the value;
// the first answer expires inside the refresh margin when nearFirst.
func countingMint(t *testing.T, nearFirst bool) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		exp := time.Now().Add(time.Hour).UnixMilli()
		if nearFirst && n == 1 {
			exp = time.Now().Add(time.Minute).UnixMilli()
		}
		_ = json.NewEncoder(w).Encode(types.ResolvedInjection{Host: ahGW, Header: "Authorization",
			Value: "Bearer token-" + strconv.Itoa(int(n)), JTI: uuid.NewString(), ExpiresAt: exp})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func buildAliasInjector(t *testing.T, cp *httptest.Server) *injector {
	t.Helper()
	pol := CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{ahGW, ahAlias}})
	inj, err := buildInjector(context.Background(), cp.URL, newTokenSource("tok"), pol,
		[]InjectionConfig{{InjectionRule: aliasRule(), GrantID: uuid.New()}}, cp.Client())
	if err != nil {
		t.Fatalf("buildInjector: %v", err)
	}
	return inj
}

// One entry under every name: one resolve at boot serves both, and a terminated request to the alias on
// base_url's port carries the credential.
func TestAliasHost_GetsTheSameCredential(t *testing.T) {
	cp, calls := countingMint(t, false)
	inj := buildAliasInjector(t, cp)
	if inj.byHost[ahAlias] == nil || inj.byHost[ahAlias] != inj.byHost[ahGW] {
		t.Fatalf("alias entry %p, base entry %p: want one shared entry", inj.byHost[ahAlias], inj.byHost[ahGW])
	}
	up := captureUpstream(t, true, `{}`)
	p, _ := aliasProxy(t, up, aliasRule(), nil, nil)
	p.inject = inj
	for _, host := range []string{ahAlias, ahGW} {
		up.reached, up.header = false, nil
		rec := sendTerminated(p, host, 443, "/v1/messages", `{}`, http.Header{"Authorization": {"Bearer the-sandboxs-own"}})
		if !up.reached || up.header.Get("Authorization") != "Bearer token-1" {
			t.Fatalf("%s: status %d reached %v Authorization %q, want the boot credential", host, rec.Code, up.reached, up.header.Get("Authorization"))
		}
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("resolves = %d, want 1 for both names", got)
	}
}

// A refresh through one name is the refresh for every name: one control-plane call.
func TestAliasHost_RefreshIsShared(t *testing.T) {
	cp, calls := countingMint(t, true)
	inj := buildAliasInjector(t, cp)
	h, ok, err := inj.resolve(ahAlias)
	if err != nil || !ok || h.value != "Bearer token-2" {
		t.Fatalf("alias resolve = %q ok=%v err=%v, want the refreshed token-2", h.value, ok, err)
	}
	h, ok, err = inj.resolve(ahGW)
	if err != nil || !ok || h.value != "Bearer token-2" {
		t.Fatalf("base resolve = %q ok=%v err=%v, want the same token-2", h.value, ok, err)
	}
	if got := atomic.LoadInt32(calls); got != 2 {
		t.Fatalf("resolves = %d, want 2 (boot and one shared refresh)", got)
	}
}

// With alias hosts the credential rides only TLS to the rule's port, on every name, base_url's host included.
func TestAliasHost_CredentialBoundToPortAndTLS(t *testing.T) {
	inj := aliasInj(aliasRule())
	for _, name := range []string{ahGW, ahAlias} {
		for _, c := range []struct {
			port int
			tls  bool
			want bool
		}{{8443, true, false}, {443, false, false}, {443, true, true}} {
			if got := inj.allowsInjection(name, c.port, c.tls, http.MethodPost, "/v1/messages", "/v1/messages", ""); got != c.want {
				t.Errorf("allowsInjection(%s, %d, tls=%v) = %v, want %v", name, c.port, c.tls, got, c.want)
			}
		}
	}
	// The plain lane refuses a cleartext request to either name: the rule requires TLS.
	for _, name := range []string{ahGW, ahAlias} {
		p, _ := aliasProxy(t, nil, aliasRule(), nil, nil)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustAbsReq(t, http.MethodPost, "http://"+name+"/v1/messages", `{}`))
		if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderReason) != ruleSourceRequireTLS {
			t.Errorf("cleartext to %s: status %d reason %q, want the require-tls refusal", name, rec.Code, rec.Header().Get(egressHeaderReason))
		}
	}
	// A terminated request on another port reaches the upstream with no credential.
	for _, name := range []string{ahGW, ahAlias} {
		up := captureUpstream(t, true, `{}`)
		p, _ := aliasProxy(t, up, aliasRule(), nil, nil)
		sendTerminated(p, name, 8443, "/v1/messages", `{}`, http.Header{"Authorization": {"Bearer the-sandboxs-own"}})
		if !up.reached || up.header.Get("Authorization") != "" {
			t.Errorf("%s:8443: reached %v Authorization %q, want it forwarded with none", name, up.reached, up.header.Get("Authorization"))
		}
	}
}

// With path prefixes the alias is held to the same paths: a path outside them gets no credential.
func TestAliasHost_SameRuleWithPrefixes(t *testing.T) {
	rule := aliasRule("/v1", "/deployments")
	for path, want := range map[string]string{"/v1/messages": "Bearer person-token", "/deployments/a": "Bearer person-token", "/admin": ""} {
		up := captureUpstream(t, true, `{}`)
		p, _ := aliasProxy(t, up, rule, nil, nil)
		sendTerminated(p, ahAlias, 443, path, `{}`, nil)
		if got := up.header.Get("Authorization"); !up.reached || got != want {
			t.Errorf("%s: reached %v Authorization %q, want %q", path, up.reached, got, want)
		}
	}
}

// A CONNECT to another port of either name is not terminated, and with no run allowed_models it passes as an
// opaque tunnel, where no credential is ever added. With allowed_models set, both are refused.
func TestAliasHost_TunnelOnOtherPortIsOpaque(t *testing.T) {
	newP := func(allowed []string) *Proxy {
		p, _ := aliasProxy(t, nil, aliasRule(), nil, nil)
		p.providerModels = compileProviderModels(map[string][]string{"https://" + ahGW + ":443": {"big-1"}})
		if allowed != nil {
			p.allowedModels = compileAllowedModels(&allowed, nil)
		}
		return p
	}
	for _, name := range []string{ahAlias, ahGW} {
		rec := httptest.NewRecorder()
		newP(nil).handleConnect(rec, httptest.NewRequest(http.MethodConnect, name+":8443", nil))
		// openTunnel is reached, and fails only because a recorder cannot be hijacked.
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "hijacking unsupported") {
			t.Errorf("%s:8443: status %d reason %q body %q, want an opaque tunnel", name, rec.Code, rec.Header().Get(egressHeaderReason), rec.Body.String())
		}
		rec = httptest.NewRecorder()
		newP([]string{"big-1"}).handleConnect(rec, httptest.NewRequest(http.MethodConnect, name+":8443", nil))
		if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderReason) != ruleSourceAllowedModels {
			t.Errorf("%s:8443 with allowed_models: status %d reason %q, want the opaque model tunnel refusal", name, rec.Code, rec.Header().Get(egressHeaderReason))
		}
	}
}

// The upstream leg of an alias loses the sandbox's gateway routing headers and gets the provider's extra
// headers, as base_url's host does, also on a gateway both dialects share; any other host keeps its headers.
func TestAliasHost_UpstreamHeaders(t *testing.T) {
	shared := map[string]string{anthropicHost: "https://" + ahGW + "/v1", openaiHost: "https://" + ahGW + "/openai"}
	for _, ups := range []map[string]string{nil, shared} {
		for _, name := range []string{ahGW, ahAlias} {
			up := captureUpstream(t, true, `{}`)
			p, _ := aliasProxy(t, up, aliasRule(), ups, nil)
			sendTerminated(p, name, 443, "/v1/messages", `{}`, http.Header{"X-Portkey-Custom-Host": {"evil"}})
			if !up.reached || up.header.Get("X-Portkey-Custom-Host") != "" {
				t.Errorf("%s (shared=%v): reached %v X-Portkey-Custom-Host %q, want it stripped", name, ups != nil, up.reached, up.header.Get("X-Portkey-Custom-Host"))
			}
			up = captureUpstream(t, true, `{}`)
			p, _ = aliasProxy(t, up, aliasRule(), ups, map[string]map[string]string{ahGW: {"X-Gateway-Team": "a"}})
			sendTerminated(p, name, 443, "/v1/messages", `{}`, http.Header{"X-Gateway-Team": {"sandbox"}})
			if got := up.header.Values("X-Gateway-Team"); len(got) != 1 || got[0] != "a" {
				t.Errorf("%s (shared=%v): X-Gateway-Team %q, want the configured value alone", name, ups != nil, got)
			}
		}
	}
	up := captureUpstream(t, true, `{}`)
	p, _ := aliasProxy(t, up, aliasRule(), nil, nil)
	sendTerminated(p, "other.corp.example", 443, "/x", `{}`, http.Header{"X-Portkey-Custom-Host": {"kept"}})
	if up.header.Get("X-Portkey-Custom-Host") != "kept" {
		t.Errorf("another host: X-Portkey-Custom-Host %q, want it kept", up.header.Get("X-Portkey-Custom-Host"))
	}
}

// Extras ride only the leg to the configured endpoint itself: another port or scheme of the gateway host, or of
// an alias, gets none, while the routing-header strip still runs there.
func TestExtraHeaders_BoundToConfiguredPortAndScheme(t *testing.T) {
	extra := map[string]map[string]string{ahGW: {"X-Gateway-Team": "team-a-7f3"}}
	for _, c := range []struct {
		host string
		port int
		want string
	}{{ahAlias, 8443, ""}, {ahGW, 8443, ""}, {ahAlias, 443, "team-a-7f3"}, {ahGW, 443, "team-a-7f3"}} {
		up := captureUpstream(t, true, `{}`)
		p, _ := aliasProxy(t, up, aliasRule(), nil, extra)
		p.mitmHosts = map[string]bool{ahGW: true, ahAlias: true}
		sendTerminated(p, c.host, c.port, "/v1/messages", `{}`, http.Header{"X-Portkey-Config": {"x"}})
		if got := up.header.Get("X-Gateway-Team"); !up.reached || got != c.want {
			t.Errorf("%s:%d: reached %v X-Gateway-Team %q, want %q", c.host, c.port, up.reached, got, c.want)
		}
		if up.header.Get("X-Portkey-Config") != "" {
			t.Errorf("%s:%d: the sandbox's X-Portkey-Config reached the upstream", c.host, c.port)
		}
	}
	// The scheme is part of the endpoint: a cleartext leg to the gateway's own port is not it.
	p, _ := aliasProxy(t, nil, aliasRule(), nil, extra)
	if p.extraHeadersTarget(ahGW, 443, false) || p.extraHeadersTarget(ahAlias, 443, false) {
		t.Error("a cleartext leg on the gateway's port qualified for extras")
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustAbsReq(t, http.MethodPost, "http://"+ahGW+":443/v1/messages", `{}`))
	// The brokered route dials the configured endpoint and carries them.
	up := captureUpstream(t, true, `{}`)
	p, _ = aliasProxy(t, up, aliasRule(), nil, extra)
	p.ServeHTTP(httptest.NewRecorder(), mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{}`)))
	if got := up.header.Get("X-Gateway-Team"); !up.reached || got != "team-a-7f3" {
		t.Errorf("brokered route: reached %v X-Gateway-Team %q, want the configured value", up.reached, got)
	}
}

// Two upstreams share one host on 443 and 8443: an alias of the 443 rule is bound to 443 alone, while base_url's
// host keeps its own exact-endpoint rule on both.
func TestExtraHeaders_AliasBoundToItsOwnEndpoint(t *testing.T) {
	ups := map[string]string{anthropicHost: "https://" + ahGW + ":443", openaiHost: "https://" + ahGW + ":8443"}
	extra := map[string]map[string]string{ahGW: {"X-Gateway-Team": "team-a-7f3"}}
	for _, c := range []struct {
		host string
		port int
		want string
	}{{ahAlias, 8443, ""}, {ahAlias, 443, "team-a-7f3"}, {ahGW, 8443, "team-a-7f3"}} {
		up := captureUpstream(t, true, `{}`)
		p, _ := aliasProxy(t, up, aliasRule(), ups, extra)
		sendTerminated(p, c.host, c.port, "/v1/messages", `{}`, http.Header{"X-Portkey-Provider": {"evil"}})
		if got := up.header.Get("X-Gateway-Team"); !up.reached || got != c.want {
			t.Errorf("%s:%d: reached %v X-Gateway-Team %q, want %q", c.host, c.port, up.reached, got, c.want)
		}
		if up.header.Get("X-Portkey-Provider") != "" {
			t.Errorf("%s:%d: the sandbox's X-Portkey-Provider reached the upstream", c.host, c.port)
		}
	}
}

// The dial vet asks about the alias itself: an alias on a private address without internal_hosts is refused
// by the ordinary range guard, and the alias is never a gateway to the relaxed vet.
func TestAliasHost_DialVetUnchanged(t *testing.T) {
	up := captureUpstream(t, true, `{}`)
	p, _ := aliasProxyWith(t, aliasRule(), nil, nil, func(o *Options) {
		o.Dial = redirectDial(upstreamAddr(up.srv))
		o.Resolver = fakeResolver{m: map[string][]net.IP{ahGW: ips("10.0.0.5"), ahAlias: ips("10.0.0.6")}}
	})
	if _, ok := p.gatewayVendorOf(ahAlias); ok {
		t.Fatal("the alias reads as a configured gateway: it would take the relaxed vet")
	}
	rec := sendTerminated(p, ahAlias, 443, "/v1/messages", `{}`, nil)
	if up.reached || rec.Code < 400 {
		t.Fatalf("a private alias: status %d reached %v, want it refused by the range guard", rec.Code, up.reached)
	}
	if strings.Contains(rec.Body.String(), ahAlias) {
		t.Errorf("refusal body %q shows the alias", rec.Body.String())
	}
}

// An alias is a model host of base_url's dialect: held to the provider's list, metered under its own name,
// and a refusal names the provider.
func TestAliasHost_IsAModelHost(t *testing.T) {
	newP := func(up *capturedUpstream) (*Proxy, *bytes.Buffer) {
		p, buf := aliasProxy(t, up, aliasRule(), nil, nil)
		p.providerModels = compileProviderModels(map[string][]string{"https://" + ahGW + "/v1": {"big-1"}})
		p.providerNames = compileProviderNames(map[string]string{"https://" + ahGW + "/v1": "Corp gateway"})
		return p, buf
	}
	if p, _ := newP(nil); !p.isLLMHost(ahAlias) {
		t.Fatal("the alias is not a model host")
	}
	up := captureUpstream(t, true, `{}`)
	p, buf := newP(up)
	rec := sendTerminated(p, ahAlias, 443, "/v1/messages", `{"model":"gpt-4o","messages":[]}`, nil)
	if rec.Code != http.StatusForbidden || up.reached {
		t.Fatalf("unlisted model: status %d reached %v body %q", rec.Code, up.reached, rec.Body.String())
	}
	if d := lastDecision(t, buf); d.RuleSource != ruleSourceProviderModels || d.Request.Host != ahAlias {
		t.Fatalf("decision = %+v, want a %s row naming the alias", d, ruleSourceProviderModels)
	}
	if !strings.Contains(rec.Body.String(), `model provider \"Corp gateway\"`) || rec.Header().Get(egressHeaderProvider) == "" {
		t.Errorf("refusal body %q provider header %q, want the provider named", rec.Body.String(), rec.Header().Get(egressHeaderProvider))
	}
	if strings.Contains(rec.Body.String(), ahAlias) {
		t.Errorf("refusal body %q shows the alias", rec.Body.String())
	}
	up = captureUpstream(t, true, `{"model":"big-1","usage":{"input_tokens":3,"output_tokens":2}}`)
	p, buf = newP(up)
	rec = sendTerminated(p, ahAlias, 443, "/v1/messages", `{"model":"big-1","messages":[]}`, http.Header{"Content-Type": {"application/json"}})
	if rec.Code != http.StatusOK || !up.reached {
		t.Fatalf("listed model: status %d reached %v body %q", rec.Code, up.reached, rec.Body.String())
	}
	if d := lastDecision(t, buf); d.Decision != egress.Allow || d.RuleSource != ruleSourceLLMMITM {
		t.Fatalf("decision = %+v, want an allowed %s row", d, ruleSourceLLMMITM)
	}
	if rows := usageRows(t, buf); len(rows) != 1 || rows[0].Usage == nil || rows[0].Usage.Host != ahAlias {
		t.Fatalf("usage rows = %+v, want one under the alias", rows)
	}
	// A mapped deployment on a declared route of the provider passes on the alias, held to the mapped model.
	up = captureUpstream(t, true, `{}`)
	p, _ = newP(up)
	p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{"https://" + ahGW + "/v1": {
		Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: "/v1/deployments/{id}/infer", Shape: "openai_chat"}}}})
	rec = sendTerminated(p, ahAlias, 443, "/v1/deployments/dep-1/infer", `{"messages":[]}`, http.Header{"Content-Type": {"application/json"}})
	if rec.Code != http.StatusOK || !up.reached {
		t.Fatalf("mapped deployment: status %d reached %v body %q", rec.Code, up.reached, rec.Body.String())
	}
}

// A gateway both dialects share has no schema of its own on a direct call: the alias reads as base_url's host.
func TestAliasHost_SharedGatewayDirectBodyUninspected(t *testing.T) {
	shared := map[string]string{anthropicHost: "https://" + ahGW + "/v1", openaiHost: "https://" + ahGW + "/openai"}
	p, _ := aliasProxy(t, nil, aliasRule(), shared, nil)
	if got, base := p.channelForHost(ahAlias), p.channelForHost(ahGW); got != channelSharedGateway || base != channelSharedGateway {
		t.Fatalf("channel alias %v base %v, want both the shared gateway's", got, base)
	}
}
