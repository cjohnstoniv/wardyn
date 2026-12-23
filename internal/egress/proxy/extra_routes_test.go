// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const extraTestAddr = "10.9.0.4"

func goodExtraRoute() ExtraRoute {
	return ExtraRoute{Name: "web", Addr: extraTestAddr, Ports: []int{8080, 9090}}
}

func TestValidateExtraRoutes(t *testing.T) {
	if err := (&Config{ExtraRoutes: []ExtraRoute{goodExtraRoute(), {Name: "db-1", Addr: "10.9.0.5", Ports: []int{5432}}}}).validateExtraRoutes(); err != nil {
		t.Fatalf("a good config: %v", err)
	}
	many := make([]ExtraRoute, 5)
	for i := range many {
		many[i] = ExtraRoute{Name: "x" + string(rune('a'+i)), Addr: "10.9.1." + string(rune('1'+i)), Ports: []int{8080}}
	}
	with := func(f func(*ExtraRoute)) *Config {
		rt := goodExtraRoute()
		f(&rt)
		return &Config{ExtraRoutes: []ExtraRoute{rt}}
	}
	for _, tc := range []struct {
		name string
		cfg  *Config
		want string
	}{
		{"five routes", &Config{ExtraRoutes: many}, "at most 4"},
		{"upper-case name", with(func(r *ExtraRoute) { r.Name = "Web" }), "extra_routes[0].name"},
		{"empty name", with(func(r *ExtraRoute) { r.Name = "" }), "extra_routes[0].name"},
		{"dash-ended name", with(func(r *ExtraRoute) { r.Name = "web-" }), "extra_routes[0].name"},
		{"41-character name", with(func(r *ExtraRoute) { r.Name = strings.Repeat("a", 41) }), "extra_routes[0].name"},
		{"host name for addr", with(func(r *ExtraRoute) { r.Addr = "svc.local" }), "extra_routes[0].addr"},
		{"addr with a port", with(func(r *ExtraRoute) { r.Addr = extraTestAddr + ":80" }), "extra_routes[0].addr"},
		{"loopback addr", with(func(r *ExtraRoute) { r.Addr = "127.0.0.1" }), "extra_routes[0].addr"},
		{"unspecified addr", with(func(r *ExtraRoute) { r.Addr = "0.0.0.0" }), "extra_routes[0].addr"},
		{"link-local addr", with(func(r *ExtraRoute) { r.Addr = "169.254.169.254" }), "extra_routes[0].addr"},
		{"no ports", with(func(r *ExtraRoute) { r.Ports = nil }), "extra_routes[0].ports"},
		{"nine ports", with(func(r *ExtraRoute) { r.Ports = []int{2000, 2001, 2002, 2003, 2004, 2005, 2006, 2007, 2008} }), "extra_routes[0].ports"},
		{"low port", with(func(r *ExtraRoute) { r.Ports = []int{80} }), "extra_routes[0].ports[0]"},
		{"high port", with(func(r *ExtraRoute) { r.Ports = []int{65536} }), "extra_routes[0].ports[0]"},
		{"repeated port", with(func(r *ExtraRoute) { r.Ports = []int{8080, 8080} }), "extra_routes[0].ports[1]"},
		{"repeated name", &Config{ExtraRoutes: []ExtraRoute{goodExtraRoute(), {Name: "web", Addr: "10.9.0.5", Ports: []int{8080}}}}, "extra_routes[1].name"},
		{"repeated addr", &Config{ExtraRoutes: []ExtraRoute{goodExtraRoute(), {Name: "db", Addr: extraTestAddr, Ports: []int{8080}}}}, "extra_routes[1].addr"},
	} {
		err := tc.cfg.validateExtraRoutes()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
	}
}

func TestValidateExtraRoutesRefusesTakenHosts(t *testing.T) {
	grant := uuid.New()
	base := func() *Config {
		return &Config{
			ViaOrgRoutes: []ViaOrgRoute{{GrantID: grant, Host: "files.example"}},
			MCPServers:   []MCPServerConfig{{Key: "docs", URL: "https://mcp.example/mcp"}},
			LocalModels:  map[string]types.LocalModelSettings{"http://llm.local:11434/v1": {Models: []string{"m"}}},
		}
	}
	cfg := base()
	cfg.ViaOrgRoutes = append(cfg.ViaOrgRoutes, ViaOrgRoute{GrantID: grant, Host: "web"}, ViaOrgRoute{GrantID: grant, Host: "10.9.0.7"})
	cfg.MCPServers = append(cfg.MCPServers, MCPServerConfig{Key: "m2", URL: "https://db/mcp"}, MCPServerConfig{Key: "m3", URL: "https://10.9.0.8/mcp"})
	cfg.LocalModels["http://cache:11434"] = types.LocalModelSettings{Models: []string{"m"}}
	cfg.LocalModels["http://10.9.0.9:11434"] = types.LocalModelSettings{Models: []string{"m"}}
	for _, tc := range []struct {
		name string
		rt   ExtraRoute
		want string
	}{
		{"via_org name", ExtraRoute{Name: "web", Addr: "10.9.0.1", Ports: []int{8080}}, "extra_routes[0].name"},
		{"via_org addr", ExtraRoute{Name: "a1", Addr: "10.9.0.7", Ports: []int{8080}}, "extra_routes[0].addr"},
		{"mcp name", ExtraRoute{Name: "db", Addr: "10.9.0.1", Ports: []int{8080}}, "extra_routes[0].name"},
		{"mcp addr", ExtraRoute{Name: "a2", Addr: "10.9.0.8", Ports: []int{8080}}, "extra_routes[0].addr"},
		{"local model name", ExtraRoute{Name: "cache", Addr: "10.9.0.1", Ports: []int{8080}}, "extra_routes[0].name"},
		{"local model addr", ExtraRoute{Name: "a3", Addr: "10.9.0.9", Ports: []int{8080}}, "extra_routes[0].addr"},
	} {
		c := *cfg
		c.ExtraRoutes = []ExtraRoute{tc.rt}
		if err := c.validateExtraRoutes(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
	}
}

func TestValidateExtraRoutesRefusesHeldHosts(t *testing.T) {
	for _, tc := range []struct {
		effect types.HostRuleEffect
		host   string
		refuse bool
	}{
		{types.HostRuleHold, "web", true},
		{types.HostRuleApproveEach, "web", true},
		{types.HostRuleDeny, "web", false},
		{types.HostRuleAllow, "web", false},
		{types.HostRuleHold, "db", false},
	} {
		c := &Config{ExtraRoutes: []ExtraRoute{goodExtraRoute()}}
		c.Policy.HostRules = []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: tc.host, Paths: []string{"/"}, Effect: types.HostRuleAllow},
			{Host: tc.host, Paths: []string{"/admin"}, Effect: tc.effect},
		}}}
		err := c.validateExtraRoutes()
		if refused := err != nil && strings.Contains(err.Error(), "extra_routes[0].name: a host rule holds"); refused != tc.refuse || (err != nil && !refused) {
			t.Errorf("%s on %s: err = %v, want refused %v", tc.effect, tc.host, err, tc.refuse)
		}
	}
}

// extraFixture is a proxy with one extra route at extraTestAddr. Its dial records the target and goes to a test
// server standing in for the extra, which records each request it gets.
type extraFixture struct {
	p       *Proxy
	buf     *bytes.Buffer
	mu      sync.Mutex
	targets []string
	got     []*http.Request
	hits    atomic.Int32
	onHit   func() // called as the extra gets a request, when set
}

func newExtraFixture(t *testing.T, routes ...ExtraRoute) *extraFixture {
	t.Helper()
	f := &extraFixture{buf: &bytes.Buffer{}}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if f.onHit != nil {
			f.onHit()
		}
		f.mu.Lock()
		f.got = append(f.got, r)
		f.mu.Unlock()
		_, _ = io.WriteString(w, "from the extra")
	}))
	t.Cleanup(up.Close)
	if len(routes) == 0 {
		routes = []ExtraRoute{goodExtraRoute()}
	}
	f.p = newProxy(Options{
		RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}),
		Sink: &decisionSink{out: f.buf, ch: make(chan queuedDecision, 64)}, Resolver: publicResolver{},
		Dial: func(ctx context.Context, network, target string) (net.Conn, error) {
			f.mu.Lock()
			f.targets = append(f.targets, target)
			f.mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, upstreamAddr(up))
		},
	})
	f.p.extras = compileExtraRoutes(routes)
	return f
}

func (f *extraFixture) do(method, rawurl string, hdr map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, rawurl, nil)
	req.RequestURI = rawurl
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	f.p.ServeHTTP(rec, req)
	return rec
}

func TestExtraRouteForwards(t *testing.T) {
	f := newExtraFixture(t)
	rec := f.do(http.MethodGet, "http://web:8080/api/items?limit=2", map[string]string{
		"Proxy-Authorization": "Basic cHJveHk6c2VjcmV0", "Authorization": "Bearer agent-token", "Cookie": "sid=abc", "X-Api-Key": "k1",
	})
	if rec.Code != http.StatusOK || rec.Body.String() != "from the extra" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) != 1 || len(f.targets) != 1 || f.targets[0] != extraTestAddr+":8080" {
		t.Fatalf("%d requests, dial targets %v, want one to %s:8080", len(f.got), f.targets, extraTestAddr)
	}
	r := f.got[0]
	if r.URL.Path != "/api/items" || r.URL.RawQuery != "limit=2" || r.Host != "web:8080" {
		t.Errorf("the extra saw %s?%s with Host %q", r.URL.Path, r.URL.RawQuery, r.Host)
	}
	if r.Header.Get("Proxy-Authorization") != "" {
		t.Errorf("Proxy-Authorization reached the extra")
	}
	if r.Header.Get("Authorization") != "Bearer agent-token" || r.Header.Get("Cookie") != "sid=abc" || r.Header.Get("X-Api-Key") != "k1" {
		t.Errorf("the agent's own credential headers changed: %v", r.Header)
	}
	d := lastDecision(t, f.buf)
	if d.Decision != egress.Allow || d.RuleSource != ruleSourceExtra || d.Request.Host != "web" || d.Request.Method != http.MethodGet || d.Request.Path != "/api/items" {
		t.Fatalf("row = %+v, want an allow by %s for host web", d, ruleSourceExtra)
	}
}

func TestExtraRouteRefusesConnect(t *testing.T) {
	f := newExtraFixture(t)
	rec := f.do(http.MethodConnect, "web:8080", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("CONNECT status %d, want 403", rec.Code)
	}
	if d := lastDecision(t, f.buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect {
		t.Fatalf("row = %+v, want a deny by %s", d, ruleSourceExtraDirect)
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

func TestExtraRouteRefusesUndeclaredPort(t *testing.T) {
	f := newExtraFixture(t)
	rec := f.do(http.MethodGet, "http://web:8081/", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	if d := lastDecision(t, f.buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect {
		t.Fatalf("row = %+v, want a deny by %s", d, ruleSourceExtraDirect)
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

func TestExtraRouteRefusesAddrDirect(t *testing.T) {
	f := newExtraFixture(t)
	for _, u := range []string{"http://" + extraTestAddr + ":8080/", "http://[::ffff:" + extraTestAddr + "]:8080/", "http://" + extraTestAddr + ":9999/"} {
		if rec := f.do(http.MethodGet, u, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", u, rec.Code)
		}
		if d := lastDecision(t, f.buf); d.Decision != egress.Deny {
			t.Errorf("%s: row = %+v, want a deny", u, d)
		}
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

// A live egress edit that denies the extra's name, bare or on its port, refuses its route as it refuses any host.
func TestExtraRouteRefusesLiveDeny(t *testing.T) {
	for _, deny := range []string{"web", "web:8080"} {
		f := newExtraFixture(t)
		f.p.policy.live.set([]string{deny})
		if rec := f.do(http.MethodGet, "http://web:8080/", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("live deny %q: status %d, want 403", deny, rec.Code)
		}
		if d := lastDecision(t, f.buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect {
			t.Fatalf("live deny %q: row = %+v, want a deny by %s", deny, d, ruleSourceExtraDirect)
		}
		if f.hits.Load() != 0 || len(f.targets) != 0 {
			t.Fatalf("live deny %q: the extra was reached: %d requests, dials %v", deny, f.hits.Load(), f.targets)
		}
	}
	f := newExtraFixture(t)
	f.p.policy.live.set([]string{"web:9090"})
	if rec := f.do(http.MethodGet, "http://web:8080/", nil); rec.Code != http.StatusOK {
		t.Fatalf("a live deny on another port: status %d, want 200", rec.Code)
	}
}

func TestExtraRouteRefusesUpgrade(t *testing.T) {
	f := newExtraFixture(t)
	for _, hdr := range []map[string]string{
		{"Upgrade": "websocket"},
		{"Connection": "keep-alive, Upgrade"},
		{"Connection": "Upgrade", "Upgrade": "websocket"},
	} {
		rec := f.do(http.MethodGet, "http://web:8080/ws", hdr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%v: status %d, want 403", hdr, rec.Code)
		}
		d := lastDecision(t, f.buf)
		if d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect || !strings.Contains(d.Cause, "http requests only") {
			t.Errorf("%v: row = %+v", hdr, d)
		}
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

func TestExtraRouteRefusedUnderPostQuantumRequire(t *testing.T) {
	f := newExtraFixture(t)
	f.p.pqRequire = true
	rec := f.do(http.MethodGet, "http://web:8080/", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	d := lastDecision(t, f.buf)
	if d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect || !strings.Contains(d.Cause, "post-quantum") {
		t.Fatalf("row = %+v", d)
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

func TestExtraRouteReservesMustRecord(t *testing.T) {
	events := &reserveEvents{}
	f := newExtraFixture(t)
	cp := newReserveCP(t, events)
	f.p.reserve = cp.reserver(spoolAdmitTimeout)
	f.onHit = func() { events.add("upstream") }
	// The agent's own credential goes as it is, so a read is not reserved, whatever it carries.
	if rec := f.do(http.MethodGet, "http://web:8080/x", map[string]string{"Authorization": "Bearer t"}); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := events.list(); len(got) != 1 || got[0] != "upstream" {
		t.Fatalf("a GET: events = %v, want the send alone", got)
	}
	// A mutating send is reserved first, with the plain lane's cause.
	if rec := f.do(http.MethodPost, "http://web:8080/x", nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := events.list(); len(got) != 3 || got[1] != "reserve" || got[2] != "upstream" {
		t.Fatalf("a POST: events = %v, want the reserve before the send", got)
	}
	// A refused reserve sends nothing and answers 503, and its row names the container, not its address.
	cp.status.Store(http.StatusServiceUnavailable)
	before := len(events.list())
	if rec := f.do(http.MethodPost, "http://web:8080/y", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("refused reserve: status %d, want 503", rec.Code)
	}
	for _, e := range events.list()[before:] {
		if e == "upstream" {
			t.Fatalf("a send after a refused reserve: %v", events.list())
		}
	}
	cp.mu.Lock()
	defer cp.mu.Unlock()
	last := cp.bodies[len(cp.bodies)-1]
	if last.Host != "web" || last.Port != 8080 || last.Method != http.MethodPost || last.Cause != reserveCauseMutating {
		t.Errorf("reserve row = %+v, want host web, port 8080, a POST, cause %s", last, reserveCauseMutating)
	}
}

// A host the policy allows that resolves to an extra's address is refused as the address is, and never dialled.
func TestExtraRouteRefusesNameResolvingToAddr(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(up.Close)
	res := fakeResolver{m: map[string][]net.IP{"svc.cluster.local": ips(extraTestAddr), "other.cluster.local": ips("10.9.0.5")}}
	p, buf := newInternalHostsProxy(t,
		types.RunPolicySpec{AllowedDomains: []string{"svc.cluster.local", "other.cluster.local"}}, res,
		[]types.InternalHost{{HostSuffix: "cluster.local", CIDRs: []string{"10.9.0.0/16"}}}, nil, nil, upstreamAddr(up))
	p.extras = compileExtraRoutes([]ExtraRoute{goodExtraRoute()})

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://other.cluster.local:8080/"))
	if rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("a name resolving elsewhere: status %d, %d requests, want it served", rec.Code, hits.Load())
	}
	for _, req := range []*http.Request{
		mustProxyReq(t, http.MethodGet, "http://svc.cluster.local:8080/"),
		connectReq(t, "svc.cluster.local:8080"),
	} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", req.Method, rec.Code)
		}
		if d := lastDecision(t, buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect {
			t.Errorf("%s: row = %+v, want a deny by %s", req.Method, d, ruleSourceExtraDirect)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("the name that resolves to the extra was dialled: %d requests", hits.Load())
	}
}

// A request inside a terminated tunnel is judged once, at the CONNECT, and dials through its own egressTarget, so
// a name that has come to resolve to the extra's address is refused there too.
func TestExtraRouteRefusesNameResolvingToAddrInsideATunnel(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(up.Close)
	res := fakeResolver{m: map[string][]net.IP{"svc.cluster.local": ips(extraTestAddr)}}
	p, buf := newInternalHostsProxy(t, types.RunPolicySpec{AllowedDomains: []string{"svc.cluster.local"}}, res,
		[]types.InternalHost{{HostSuffix: "cluster.local", CIDRs: []string{"10.9.0.0/16"}}}, nil, nil, upstreamAddr(up))
	p.extras = compileExtraRoutes([]ExtraRoute{goodExtraRoute()})

	rec := httptest.NewRecorder()
	p.serveMITMRequest(rec, httptest.NewRequest(http.MethodGet, "https://svc.cluster.local:8080/", nil), "svc.cluster.local", 8080)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
	if d := lastDecision(t, buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect || d.Cause != extraDirectCause {
		t.Fatalf("row = %+v, want a deny by %s naming the route", d, ruleSourceExtraDirect)
	}
	if hits.Load() != 0 {
		t.Fatalf("the name that resolves to the extra was dialled: %d requests", hits.Load())
	}
}

// The extra's allow row says the proxy dialled it itself, not through an upstream proxy the route never uses.
func TestExtraRouteRowIsDirectWithAnUpstreamProxy(t *testing.T) {
	f := newExtraFixture(t)
	f.p.upstream = mustUpstream(t, "127.0.0.1:1") // nothing listens: the route must not chain through it
	if rec := f.do(http.MethodGet, "http://web:8080/", nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %q, want it served", rec.Code, rec.Body.String())
	}
	if d := lastDecision(t, f.buf); d.Decision != egress.Allow || d.RuleSource != ruleSourceExtra || d.Via != viaDirect {
		t.Fatalf("row = %+v, want an allow by %s with via %q", d, ruleSourceExtra, viaDirect)
	}
	if len(f.targets) != 1 || f.targets[0] != extraTestAddr+":8080" {
		t.Fatalf("dial targets %v, want the extra's address alone", f.targets)
	}
}

// The extra's address spelled as an AllowedDomains entry is trusted by the literal guard; the route still refuses it.
func TestExtraRouteRefusesTrustedAddrLiteral(t *testing.T) {
	f := newExtraFixture(t)
	f.p.policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{extraTestAddr}})
	for _, u := range []string{"http://" + extraTestAddr + ":8080/", "http://" + extraTestAddr + ":9999/"} {
		if rec := f.do(http.MethodGet, u, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", u, rec.Code)
		}
		if d := lastDecision(t, f.buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceExtraDirect {
			t.Errorf("%s: row = %+v, want a deny by %s", u, d, ruleSourceExtraDirect)
		}
	}
	if f.hits.Load() != 0 || len(f.targets) != 0 {
		t.Fatalf("the extra was reached: %d requests, dials %v", f.hits.Load(), f.targets)
	}
}

// The gateway's identity and call id headers are the proxy's to set, so a forged one never reaches the extra.
func TestExtraRouteStripsGatewayHeaders(t *testing.T) {
	f := newExtraFixture(t)
	f.p.gatewayRoutes = gwidRoutes()
	rec := f.do(http.MethodGet, "http://web:8080/", map[string]string{gatewayIdentityHeader: gwidForged, gatewayCallIDHeader: gwidCallID, "X-Other": "kept"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) != 1 {
		t.Fatalf("%d requests reached the extra", len(f.got))
	}
	h := f.got[0].Header
	if h.Get(gatewayIdentityHeader) != "" || h.Get(gatewayCallIDHeader) != "" || h.Get("X-Other") != "kept" {
		t.Errorf("the extra saw %v, want the gateway headers gone and the rest kept", h)
	}
}

// A proxy built through the server's wiring routes the config's extra routes.
func TestExtraRouteWiredThroughServer(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(cp.Close)
	var seen atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Host)
		_, _ = io.WriteString(w, "from the extra")
	}))
	t.Cleanup(up.Close)
	cfg, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":%q,"run_token":"t","extra_routes":[{"name":"web","addr":%q,"ports":[8080]}]}`,
		uuid.New(), cp.URL, extraTestAddr))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newServer(context.Background(), cfg, cp.Client(), &bytes.Buffer{}, serverHooks{dial: redirectDial(upstreamAddr(up)), res: publicResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	rec := httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://web:8080/"))
	if rec.Code != http.StatusOK || rec.Body.String() != "from the extra" || seen.Load() != "web:8080" {
		t.Fatalf("status %d body %q, extra saw host %v; want it served by the extra as web:8080", rec.Code, rec.Body.String(), seen.Load())
	}
}

// A model host's SDK error carries the fix for a refusal that names an extra container's address.
func TestExtraRouteHintForAModelHostResolvingToAddr(t *testing.T) {
	p, _ := newInternalHostsProxy(t, types.RunPolicySpec{AllowedDomains: []string{anthropicHost}}, publicResolver{}, nil, nil, nil, "127.0.0.1:1")
	p.extras = compileExtraRoutes([]ExtraRoute{{Name: "web", Addr: "93.184.216.34", Ports: []int{443}}})
	rec := httptest.NewRecorder()
	p.serveMITMRequest(rec, httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader("{}")), anthropicHost, 443)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want a refusal", rec.Code)
	}
	var body struct{ Error struct{ Message string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !strings.Contains(body.Error.Message, "reach an extra container as http://<name>:<port> through the proxy") {
		t.Fatalf("body %q (%v) does not carry the hint", rec.Body.String(), err)
	}
}

// The MCP broker and the git broker dial a name the policy allows, so a name that resolves to an extra
// container's address is refused there too, under the same deny source as every other lane.
func TestExtraRouteBrokersRefuseNameResolvingToAddr(t *testing.T) {
	extras := compileExtraRoutes([]ExtraRoute{{Name: "web", Addr: "93.184.216.34", Ports: []int{443}}})
	t.Run("mcp_broker", func(t *testing.T) {
		f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
		f.p.extras = extras
		rec := f.post(t, mcpToken("claude-code"), "github", mcpInit)
		if rec.Code != http.StatusBadGateway || f.up.hitCount() != 0 || len(f.dialled()) != 0 {
			t.Fatalf("status %d, %d hits, dialled %v; want 502 and nothing dialled", rec.Code, f.up.hitCount(), f.dialled())
		}
		wantDecision(t, f.buf, egress.Deny, ruleSourceExtraDirect)
	})
	t.Run("git_broker", func(t *testing.T) {
		up := newGitBrokerUpstream(t, "GH-VALUE")
		p, buf := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))
		p.extras = extras
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, "/wardyn/gh/octocat/hello-world.git/info/refs?service=git-upload-pack", nil))
		if rec.Code != http.StatusBadGateway || up.gitHits != 0 {
			t.Fatalf("status %d, %d forge requests; want 502 and none", rec.Code, up.gitHits)
		}
		wantDecision(t, buf, egress.Deny, ruleSourceExtraDirect)
	})
}
