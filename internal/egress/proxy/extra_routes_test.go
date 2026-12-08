// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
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
	if rec := f.do(http.MethodGet, "http://web:8080/x", map[string]string{"Authorization": "Bearer t"}); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := events.list(); len(got) != 2 || got[0] != "reserve" || got[1] != "upstream" {
		t.Fatalf("order = %v, want the reserve before the send", got)
	}
	// A refused reserve sends nothing and answers 503.
	cp.status.Store(http.StatusServiceUnavailable)
	before := len(events.list())
	if rec := f.do(http.MethodGet, "http://web:8080/y", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("refused reserve: status %d, want 503", rec.Code)
	}
	for _, e := range events.list()[before:] {
		if e == "upstream" {
			t.Fatalf("a send after a refused reserve: %v", events.list())
		}
	}
}
