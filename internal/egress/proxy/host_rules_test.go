// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const hrHost = "api.example.com"

// hrSets is two layers' sets for hrHost: one allows GET under /public and /repos, the other allows GET
// and denies DELETE everywhere, so a request passes only where both allow.
func hrSets() []types.HostRuleSet {
	return []types.HostRuleSet{
		{Rules: []types.HostRule{{Host: hrHost, Methods: []string{"GET"}, Paths: []string{"/public", "/repos"}, Effect: types.HostRuleAllow}}},
		{Rules: []types.HostRule{
			{Host: hrHost, Methods: []string{"DELETE"}, Effect: types.HostRuleDeny},
			{Host: hrHost, Methods: []string{"GET"}, Effect: types.HostRuleAllow},
		}},
	}
}

type hrOpts struct {
	noCA      bool
	mitmHosts []string
	vm        bool
}

func hrProxy(t *testing.T, o hrOpts, upstream *httptest.Server) (*Proxy, *bytes.Buffer, []byte) {
	t.Helper()
	buf := &bytes.Buffer{}
	sink := &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}
	opts := Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: hrSets()}),
		Sink:            sink,
		Resolver:        publicResolver{},
		Dial:            redirectDial(upstreamAddr(upstream)),
		TLSClientConfig: testInsecureTLSConfig,
		MITMHosts:       o.mitmHosts,
	}
	var certPEM []byte
	if !o.noCA {
		var keyPEM []byte
		certPEM, keyPEM = genTestCA(t)
		ca, err := newCertAuthority(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("newCertAuthority: %v", err)
		}
		opts.CA = ca
	}
	p := newProxy(opts)
	p.vm = o.vm
	return p, buf, certPEM
}

// hrConnect sends a CONNECT to hrHost:port and returns the response status and, on 200, the raw conn.
func hrConnect(t *testing.T, proxyURL string, port string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	target := net.JoinHostPort(hrHost, port)
	if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, conn, br
}

// hrInner sends one request inside an opened tunnel, trusting caPEM; it reports the status.
func hrInner(t *testing.T, conn net.Conn, caPEM []byte, method, path string, hdr ...string) int {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	tc := tls.Client(conn, &tls.Config{ServerName: hrHost, RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("a rule host's tunnel was not opened by the proxy (TLS to the proxy's certificate failed): %v", err)
	}
	return hrSend(t, tc, method, path, hdr...)
}

// hrSend writes one request on c, with each of hdr as a header line, and returns the status.
func hrSend(t *testing.T, c net.Conn, method, path string, hdr ...string) int {
	t.Helper()
	extra := ""
	for _, h := range hdr {
		extra += h + "\r\n"
	}
	if _, err := io.WriteString(c, method+" "+path+" HTTP/1.1\r\nHost: "+hrHost+"\r\n"+extra+"Content-Length: 0\r\n\r\n"); err != nil {
		t.Fatalf("write inner request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func hrRows(t *testing.T, buf fmt.Stringer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var d egress.DecisionLog
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("decode decision row %q: %v", line, err)
		}
		out = append(out, d)
	}
	return out
}

// TestHostRulesJudgeEachRequestInsideTheTunnel: a rule host's CONNECT is always opened, and each request
// inside passes only where every set naming the host allows it.
func TestHostRulesJudgeEachRequestInsideTheTunnel(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/public/a", http.StatusOK},
		{"GET", "/repos", http.StatusOK},
		{"POST", "/public", http.StatusForbidden},  // the first set names GET only
		{"DELETE", "/repos", http.StatusForbidden}, // the second set denies DELETE
		{"GET", "/admin", http.StatusForbidden},    // the first set matches no rule
		{"GET", "/public/../admin", http.StatusForbidden},
		{"GET", "/public/..%2Fadmin", http.StatusForbidden},
		{"GET", "/%70ublic", http.StatusOK},
	} {
		cu := captureUpstream(t, true, "ok")
		p, buf, caPEM := hrProxy(t, hrOpts{}, cu.srv)
		srv := httptest.NewServer(p)
		status, conn, _ := hrConnect(t, srv.URL, "443")
		if status != http.StatusOK {
			t.Fatalf("CONNECT to a rule host with a CA = %d, want 200", status)
		}
		got := hrInner(t, conn, caPEM, tc.method, tc.path)
		srv.Close()
		if got != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, got, tc.want)
		}
		if tc.want == http.StatusForbidden {
			if cu.reached {
				t.Errorf("%s %s reached the upstream", tc.method, tc.path)
			}
			found := false
			for _, d := range hrRows(t, buf) {
				if d.RuleSource == ruleSourceHostRule && d.Decision == egress.Deny && strings.HasPrefix(d.Cause, "host rules: ") {
					found = true
				}
			}
			if !found {
				t.Errorf("%s %s: no policy:host-rule deny row naming the set:\n%s", tc.method, tc.path, buf.String())
			}
		}
	}
}

// TestHostRulesRefuseAPathNotInNormalForm: beside an allow-all rule, a deny on /admin. An upstream that
// resolves /admin//../users by RFC 3986 reads /admin/users, so on a rule host a path with an empty, "."
// or ".." segment, or a ";", is refused rather than judged in a form the host does not read.
func TestHostRulesRefuseAPathNotInNormalForm(t *testing.T) {
	for _, tc := range []struct {
		path  string
		want  int
		cause string
	}{
		{"/admin//../users", http.StatusForbidden, "not in normal form"},
		{"/users/./x", http.StatusForbidden, "not in normal form"},
		{"/admin", http.StatusForbidden, "rule 0 denies"},
		{"/Admin", http.StatusForbidden, "differs only in case"},
		{"/admin;x=1", http.StatusForbidden, "not in normal form"},
		{"/users", http.StatusOK, ""},
	} {
		cu := captureUpstream(t, true, "ok")
		p, buf, caPEM := hrProxy(t, hrOpts{}, cu.srv)
		p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: hrHost, Paths: []string{"/admin"}, Effect: types.HostRuleDeny},
			{Host: hrHost, Effect: types.HostRuleAllow},
		}}}
		srv := httptest.NewServer(p)
		status, conn, _ := hrConnect(t, srv.URL, "443")
		if status != http.StatusOK {
			t.Fatalf("CONNECT = %d, want 200", status)
		}
		got := hrInner(t, conn, caPEM, http.MethodGet, tc.path)
		srv.Close()
		if got != tc.want || (got == http.StatusForbidden) == cu.reached {
			t.Errorf("GET %s = %d reached=%v, want %d", tc.path, got, cu.reached, tc.want)
		}
		if tc.cause != "" && !slices.ContainsFunc(hrRows(t, buf), func(d egress.DecisionLog) bool {
			return d.RuleSource == ruleSourceHostRule && strings.Contains(d.Cause, tc.cause)
		}) {
			t.Errorf("GET %s: no policy:host-rule row with %q:\n%s", tc.path, tc.cause, buf.String())
		}
	}
}

// TestHostRulesRefuseAnEscapedSpellingOfADeniedPath: beside allow-all, a deny holds for the other spelling of its
// path. The plain lane forwards a path as the request spelled it, and a tunnel's is sent re-escaped, so /%24other
// reaches the host as /$other there; either way the host may read both spellings as one path.
func TestHostRulesRefuseAnEscapedSpellingOfADeniedPath(t *testing.T) {
	for _, tc := range []struct {
		tunnel              bool
		rule, path, reached string // reached is the path the host is sent, "" when the request is refused
	}{
		{false, "/v1.0/$batch", "/v1.0/%24batch", ""},
		{false, "/v1.0/%24batch", "/v1.0/$batch", ""},
		{false, "/v1.0/$batch", "/v1.0/%24other", "/v1.0/%24other"},
		{true, "/v1.0/$batch", "/v1.0/%24batch", ""},
		{true, "/v1.0/%24batch", "/v1.0/$batch", ""},
		{true, "/v1.0/$batch", "/v1.0/%24other", "/v1.0/$other"},
	} {
		var got atomic.Value
		start := httptest.NewServer
		if tc.tunnel {
			start = httptest.NewTLSServer
		}
		up := start(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got.Store(r.RequestURI) }))
		t.Cleanup(up.Close)
		p, _, caPEM := hrProxy(t, hrOpts{}, up)
		p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: hrHost, Paths: []string{tc.rule}, Effect: types.HostRuleDeny},
			{Host: hrHost, Effect: types.HostRuleAllow},
		}}}
		srv := httptest.NewServer(p)
		t.Cleanup(srv.Close)
		var status int
		if tc.tunnel {
			_, conn, _ := hrConnect(t, srv.URL, "443")
			status = hrInner(t, conn, caPEM, http.MethodGet, tc.path)
		} else {
			conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			status = hrSend(t, conn, http.MethodGet, "http://"+hrHost+tc.path)
		}
		reached, _ := got.Load().(string)
		if reached != tc.reached || (status == http.StatusForbidden) != (tc.reached == "") {
			t.Errorf("tunnel=%v deny %s: GET %s = %d, the host got %q, want %q", tc.tunnel, tc.rule, tc.path, status, reached, tc.reached)
		}
	}
}

// servletParamGET sends GET path inside a tunnel to a rule host whose rules are a deny on /admin beside
// allow-all, in front of an upstream that drops ";" path parameters before routing (as a Servlet container
// does, so /admin;x=1 is its /admin). It reports the status, how often the upstream was reached and the rows.
func servletParamGET(t *testing.T, path string) (int, int32, string) {
	t.Helper()
	var reached atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		segs := strings.Split(r.URL.EscapedPath(), "/")
		for i, s := range segs {
			segs[i], _, _ = strings.Cut(s, ";")
		}
		_, _ = io.WriteString(w, "served "+strings.Join(segs, "/"))
	}))
	t.Cleanup(up.Close)
	p, buf, caPEM := hrProxy(t, hrOpts{}, up)
	p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: hrHost, Paths: []string{"/admin"}, Effect: types.HostRuleDeny},
		{Host: hrHost, Effect: types.HostRuleAllow},
	}}}
	srv := httptest.NewServer(p)
	defer srv.Close()
	status, conn, _ := hrConnect(t, srv.URL, "443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT = %d, want 200", status)
	}
	return hrInner(t, conn, caPEM, http.MethodGet, path), reached.Load(), buf.String()
}

// TestHostRulesRefusePathParameters: each spelling of a path parameter, literal or encoded in either case,
// at the end or mid-path, is refused on a rule host before an upstream that drops parameters is reached;
// a plain path still forwards.
func TestHostRulesRefusePathParameters(t *testing.T) {
	for _, tc := range []struct {
		path    string
		refused bool
	}{
		{"/admin;x=1", true},
		{"/admin%3Bx=1", true},
		{"/admin%3bx=1", true},
		{"/admin%3Bx/users", true},
		{"/admin;x=1/users", true},
		{"/users", false},
	} {
		status, reached, rows := servletParamGET(t, tc.path)
		if tc.refused && (status != http.StatusForbidden || reached != 0 || !strings.Contains(rows, "not in normal form")) {
			t.Errorf("GET %s = %d, upstream reached %d time(s), want 403, never reached, with a normal-form row:\n%s", tc.path, status, reached, rows)
		}
		if !tc.refused && (status != http.StatusOK || reached != 1) {
			t.Errorf("GET %s = %d, upstream reached %d time(s), want 200 once", tc.path, status, reached)
		}
	}
}

// TestHostRulesRefuseRouteOverrideHeaders: a host may run the method or path an override header names in
// place of the request line's, so on a rule host such a request is refused, on the terminated lane and on a
// brokered forward alike (one helper, routeOverrideCause), even where the rules allow the request line.
func TestHostRulesRefuseRouteOverrideHeaders(t *testing.T) {
	rules := []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: hrHost, Methods: []string{"DELETE"}, Effect: types.HostRuleDeny},
		{Host: hrHost, Paths: []string{"/admin"}, Effect: types.HostRuleDeny},
		{Host: hrHost, Effect: types.HostRuleAllow},
	}}}
	for _, tc := range []struct {
		method, header string
		refused        bool
	}{
		{"POST", "X-HTTP-Method-Override: DELETE", true},
		{"POST", "X-HTTP-Method: DELETE", true},
		{"POST", "X-Method-Override: delete", true},
		{"POST", "X-HTTP-Method-Override: post", false}, // names the request's own method
		{"POST", "X_HTTP_Method_Override: DELETE", true},
		{"POST", "x-http-METHOD-override: DELETE", true},
		{"POST", "X_Method_Override: delete", true},
		{"POST", "X.HTTP.Method.Override: DELETE", true},
		{"POST", "x~http~method~override: DELETE", true},
		{"POST", "X+Method+Override: delete", true},
		{"POST", "x.http.method: post", false},
		{"POST", "x_http_method: post", false},
		{"GET", "X-Original-URL: /admin", true},
		{"GET", "X-Rewrite-URL: /admin", true},
		{"GET", "X.Original.URL: /admin", true},
		{"GET", "x~rewrite~url: /admin", true},
		{"GET", "X+Forwarded+Prefix: /admin", true},
		{"GET", "X-Override-URL: /admin", true},
		{"GET", "X-Unrelated: /admin", false},
	} {
		t.Run("tunnel "+tc.header, func(t *testing.T) {
			cu := captureUpstream(t, true, "ok")
			p, buf, caPEM := hrProxy(t, hrOpts{}, cu.srv)
			p.policy.hostRules = rules
			srv := httptest.NewServer(p)
			status, conn, _ := hrConnect(t, srv.URL, "443")
			if status != http.StatusOK {
				t.Fatalf("CONNECT = %d", status)
			}
			got := hrInner(t, conn, caPEM, tc.method, "/public", tc.header)
			srv.Close()
			if tc.refused != (got == http.StatusForbidden) || tc.refused == cu.reached {
				t.Errorf("%s /public with %s = %d reached=%v, want refused=%v", tc.method, tc.header, got, cu.reached, tc.refused)
			}
			if tc.refused && !strings.Contains(buf.String(), "carries") {
				t.Errorf("no row naming the override:\n%s", buf.String())
			}
		})
		t.Run("brokered "+tc.header, func(t *testing.T) {
			p, _, _ := hrProxy(t, hrOpts{}, captureUpstream(t, true, "ok").srv)
			p.policy.hostRules = rules
			req := httptest.NewRequest(tc.method, "https://"+hrHost+"/public", nil)
			k, v, _ := strings.Cut(tc.header, ": ")
			req.Header.Set(k, v)
			if _, err := p.outboundHostRuleRefused(req); tc.refused != errors.Is(err, errHostRuleRefused) {
				t.Errorf("outbound %s /public with %s: err %v, want refused=%v", tc.method, tc.header, err, tc.refused)
			}
		})
	}
}

// TestHostRulesRefuseAnUninspectedConnect: no CA, and a port the proxy does not open for the host, each refuse
// the CONNECT with policy:host-rule-needs-inspection, never an opaque tunnel, on a VM run's proxy as on a container's.
func TestHostRulesRefuseAnUninspectedConnect(t *testing.T) {
	for name, tc := range map[string]struct {
		o    hrOpts
		port string
	}{
		"no CA":                    {hrOpts{noCA: true}, "443"},
		"uninspected port":         {hrOpts{mitmHosts: []string{hrHost + ":443"}}, "8443"},
		"VM run, no CA":            {hrOpts{noCA: true, vm: true}, "443"},
		"VM run, uninspected port": {hrOpts{mitmHosts: []string{hrHost + ":443"}, vm: true}, "8443"},
	} {
		cu := captureUpstream(t, true, "ok")
		p, buf, _ := hrProxy(t, tc.o, cu.srv)
		srv := httptest.NewServer(p)
		status, _, _ := hrConnect(t, srv.URL, tc.port)
		srv.Close()
		if status == http.StatusOK {
			t.Errorf("%s: CONNECT to a rule host = 200, want a refusal", name)
		}
		if !strings.Contains(buf.String(), `"rule_source":"`+ruleSourceHostRuleNeedsInspection+`"`) {
			t.Errorf("%s: no %s row:\n%s", name, ruleSourceHostRuleNeedsInspection, buf.String())
		}
	}
	// The inspected port of the same entry opens, on a VM run's proxy as on a container's: a guest's own
	// proxy client reaches this path unchanged (vmnet's proxyDirect).
	for _, vm := range []bool{false, true} {
		cu := captureUpstream(t, true, "ok")
		p, _, caPEM := hrProxy(t, hrOpts{mitmHosts: []string{hrHost + ":443"}, vm: vm}, cu.srv)
		srv := httptest.NewServer(p)
		status, conn, _ := hrConnect(t, srv.URL, "443")
		if status != http.StatusOK || hrInner(t, conn, caPEM, "GET", "/public") != http.StatusOK {
			t.Errorf("vm=%v: CONNECT on the inspected port = %d, want 200 and an allowed GET", vm, status)
		}
		srv.Close()
	}
}

// TestHostRulesJudgePlainHTTP: a plain-HTTP request to a rule host is judged by its path, no CA needed.
func TestHostRulesJudgePlainHTTP(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/public", http.StatusOK},
		{"GET", "/admin", http.StatusForbidden},
		{"GET", "/public/%2e%2e/admin", http.StatusForbidden},
		{"GET", "/public//x", http.StatusForbidden}, // an empty segment is not normal form
		{"GET", "/public%00", http.StatusForbidden},
	} {
		cu := captureUpstream(t, false, "ok")
		p, buf, _ := hrProxy(t, hrOpts{noCA: true}, cu.srv)
		srv := httptest.NewServer(p)
		conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, tc.method+" http://"+hrHost+tc.path+" HTTP/1.1\r\nHost: "+hrHost+"\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: tc.method})
		if err != nil {
			t.Fatalf("%s %s: read response: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		_ = conn.Close()
		srv.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("plain %s %s = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
		if tc.want == http.StatusForbidden && (cu.reached || !strings.Contains(buf.String(), `"rule_source":"policy:host-rule"`)) {
			t.Errorf("plain %s %s: reached=%v, rows:\n%s", tc.method, tc.path, cu.reached, buf.String())
		}
	}
}

// TestHostRulesImposeNothingOnOtherHosts: a host no set names keeps today's lanes.
func TestHostRulesImposeNothingOnOtherHosts(t *testing.T) {
	p := CompilePolicy(types.RunPolicySpec{HostRules: hrSets()})
	if p.namesRuleHost("other.example.com") || !p.namesRuleHost(hrHost) {
		t.Error("namesRuleHost should name exactly the rule hosts")
	}
}

// TestConfigHostRulesLoadOnEveryRoute: a rule on a host a broker or a via_org route serves is judged on each
// request (host_rules_broker_test.go, host_rules_via_org_test.go), and a VM run's guest flows reach the same
// paths (vmnet_host_rules_test.go), so each loads.
func TestConfigHostRulesLoadOnEveryRoute(t *testing.T) {
	rule := func(h string) []types.HostRuleSet {
		return []types.HostRuleSet{{Rules: []types.HostRule{{Host: h, Effect: types.HostRuleAllow}}}}
	}
	gitGrant := uuid.New()
	for name, c := range map[string]Config{
		"VM run":      {Policy: types.RunPolicySpec{HostRules: rule(hrHost)}, VM: true},
		"model route": {Policy: types.RunPolicySpec{HostRules: rule("api.anthropic.com")}},
		"git broker":  {Policy: types.RunPolicySpec{HostRules: rule("github.com")}, GitGrants: map[string]uuid.UUID{"o/r": uuid.New()}},
		"pat broker":  {Policy: types.RunPolicySpec{HostRules: rule("dev.azure.com")}, PATGrants: map[string]PATGrant{"dev.azure.com": {}}},
		"mcp broker":  {Policy: types.RunPolicySpec{HostRules: rule("mcp.example.com")}, MCPServers: []MCPServerConfig{{URL: "https://mcp.example.com/mcp"}}},
		"local model": {Policy: types.RunPolicySpec{HostRules: rule("models.internal")}, LocalModels: map[string]types.LocalModelSettings{"models.internal:11434": {}}},
		"via_org":     {Policy: types.RunPolicySpec{HostRules: rule("corp.example.com")}, ViaOrgRoutes: []ViaOrgRoute{{Host: "corp.example.com"}}},
		"via_org git": {Policy: types.RunPolicySpec{HostRules: rule("github.com")}, GitGrants: map[string]uuid.UUID{"o/r": gitGrant}, ViaOrgRoutes: []ViaOrgRoute{{GrantID: gitGrant, Host: "github.com"}}},
	} {
		if err := c.validateHostRules(); err != nil {
			t.Errorf("%s: a rule on a host judged per request was refused: %v", name, err)
		}
	}
}

// TestHostRulesRefusePrefixOverrideHeaders: a path, prefix or host header (X-Forwarded-Prefix, X-Script-Name,
// X-Forwarded-Host, X-Original-URI, X-Forwarded-Uri), in any case and with '-' or '_', can make a host serve
// another route than the request line's. On a rule host such a request is refused with a policy:host-rule
// row, on the plain lane, inside a tunnel and on the brokered model route alike, though the rules allow the
// request line: X-Script-Name /public turns /public/admin/x into /admin/x.
func TestHostRulesRefusePrefixOverrideHeaders(t *testing.T) {
	ruled := func(host, allow, deny string) []types.HostRuleSet {
		return []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: host, Paths: []string{deny}, Effect: types.HostRuleDeny},
			{Host: host, Paths: []string{allow}, Effect: types.HostRuleAllow},
		}}}
	}
	refusedRow := func(log string) bool {
		return strings.Contains(log, `"rule_source":"`+ruleSourceHostRule+`"`) && strings.Contains(log, "carries")
	}
	t.Run("tunnel X_Script_Name", func(t *testing.T) {
		cu := captureUpstream(t, true, "ok")
		p, buf, caPEM := hrProxy(t, hrOpts{}, cu.srv)
		p.policy.hostRules = ruled(hrHost, "/public", "/admin")
		srv := httptest.NewServer(p)
		defer srv.Close()
		status, conn, _ := hrConnect(t, srv.URL, "443")
		if status != http.StatusOK {
			t.Fatalf("CONNECT = %d", status)
		}
		if got := hrInner(t, conn, caPEM, "GET", "/public/admin/x", "X_Script_Name: /public"); got != http.StatusForbidden || cu.reached || !refusedRow(buf.String()) {
			t.Errorf("inner GET /public/admin/x with X_Script_Name = %d reached=%v, want a policy:host-rule refusal:\n%s", got, cu.reached, buf.String())
		}
	})
	for _, h := range []string{"X-Script-Name", "X-Forwarded-Prefix", "X-Forwarded-Host",
		"X_Script_Name", "X_Forwarded_Host", "X-Original-URI", "X-Forwarded-Uri", "X-Original-Host", "Forwarded",
		"X-Host", "X-Forwarded-Server", "x-method", "X-METHOD", "x_ms_http_method", "X-Original-Method", "X-Forwarded-Method"} {
		t.Run("plain "+h, func(t *testing.T) {
			cu := captureUpstream(t, false, "ok")
			buf := &bytes.Buffer{}
			p := newProxy(Options{RunID: uuid.New(), Resolver: publicResolver{}, Dial: redirectDial(upstreamAddr(cu.srv)),
				Sink:   &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
				Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: ruled(hrHost, "/public", "/admin")})})
			srv := httptest.NewServer(p)
			defer srv.Close()
			conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_, _ = io.WriteString(conn, "GET http://"+hrHost+"/public/admin/x HTTP/1.1\r\nHost: "+hrHost+"\r\n"+h+": /public\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || cu.reached || !refusedRow(buf.String()) {
				t.Errorf("GET /public/admin/x with %s = %d reached=%v, want a policy:host-rule refusal:\n%s", h, resp.StatusCode, cu.reached, buf.String())
			}
		})
		t.Run("model route "+h, func(t *testing.T) {
			up := newRawUpstream(t, `{}`)
			p, buf := llmChecksProxy(t, types.RunPolicySpec{HostRules: ruled(openaiHost, "/v1", "/models")}, "", up)
			req := mustLocalReq(t, http.MethodGet, llmOpenAIPrefix+"v1/models", nil)
			req.Header.Set(h, "/v1")
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || up.reached || !refusedRow(buf.String()) {
				t.Errorf("GET /v1/models with %s = %d reached=%v, want a policy:host-rule refusal:\n%s", h, rec.Code, up.reached, buf.String())
			}
		})
	}
}

// plainHostRuleRequest sends raw on the plain lane of a proxy whose rules allow /public on hrHost and
// deny /admin, and answers the status, the upstream's view and the decision rows.
func plainHostRuleRequest(t *testing.T, raw string) (int, *capturedUpstream, string) {
	t.Helper()
	cu := captureUpstream(t, false, "ok")
	buf := &bytes.Buffer{}
	p := newProxy(Options{RunID: uuid.New(), Resolver: publicResolver{}, Dial: redirectDial(upstreamAddr(cu.srv)),
		Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: hrHost, Paths: []string{"/admin"}, Effect: types.HostRuleDeny},
			{Host: hrHost, Paths: []string{"/public"}, Effect: types.HostRuleAllow},
		}}}})})
	srv := httptest.NewServer(p)
	defer srv.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, raw)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, cu, buf.String()
}

// Headers outside the override lists, close as some are to listed names, reach the host as sent.
func TestHostRulesLeaveOtherHeadersAlone(t *testing.T) {
	headers := [][2]string{{"X-Forwarded-For", "10.0.0.1"}, {"X-Forwarded-Proto", "https"}, {"X-Hosted-By", "a"},
		{"X-Http-Method-Hint", "DELETE"}, {"X-Methods", "DELETE"}, {"Method", "DELETE"}, {"X-Host-Hint", "b"}}
	raw := "GET http://" + hrHost + "/public/x HTTP/1.1\r\nHost: " + hrHost + "\r\n"
	for _, h := range headers {
		raw += h[0] + ": " + h[1] + "\r\n"
	}
	status, cu, rows := plainHostRuleRequest(t, raw+"\r\n")
	if status != http.StatusOK || !cu.reached {
		t.Fatalf("GET /public/x with no override = %d reached=%v, want it allowed:\n%s", status, cu.reached, rows)
	}
	for _, h := range headers {
		if got := cu.header.Get(h[0]); got != h[1] && h[0] != "X-Forwarded-For" { // the proxy may append its own hop
			t.Errorf("%s reached the host as %q, want %q", h[0], got, h[1])
		}
	}
}

// A header the Connection header names is never forwarded, so the rules judge the request without it: an
// override named there is dropped as the request arrives, and the host gets the request line the rules judged.
func TestHostRulesJudgeARequestWithoutItsConnectionNamedHeaders(t *testing.T) {
	raw := "GET http://" + hrHost + "/public/x HTTP/1.1\r\nHost: " + hrHost + "\r\n" +
		"Connection: X-HTTP-Method-Override\r\nX-HTTP-Method-Override: DELETE\r\n\r\n"
	status, cu, rows := plainHostRuleRequest(t, raw)
	if status != http.StatusOK || !cu.reached {
		t.Fatalf("GET /public/x with a Connection-named override = %d reached=%v, want it judged as the GET it is:\n%s", status, cu.reached, rows)
	}
	if got := cu.header.Get("X-HTTP-Method-Override"); got != "" {
		t.Errorf("the host got X-HTTP-Method-Override %q, which the rules did not judge", got)
	}
}

// A trailer the request declares is judged by its name, before any value arrives: a declared override is
// refused like the header, and another trailer is not.
func TestHostRulesRefuseDeclaredOverrideTrailers(t *testing.T) {
	chunked := func(trailer string) string {
		return "POST http://" + hrHost + "/public/x HTTP/1.1\r\nHost: " + hrHost + "\r\nTransfer-Encoding: chunked\r\nTrailer: " +
			trailer + "\r\n\r\n2\r\nhi\r\n0\r\n\r\n"
	}
	for _, name := range []string{"X-Original-URL", "x_script_name", "X-HTTP-Method-Override", "X-Method", "Forwarded"} {
		status, cu, rows := plainHostRuleRequest(t, chunked(name))
		if status != http.StatusForbidden || cu.reached || !strings.Contains(rows, `"rule_source":"`+ruleSourceHostRule+`"`) || !strings.Contains(rows, "trailer") {
			t.Errorf("POST /public/x declaring a %s trailer = %d reached=%v, want a policy:host-rule refusal naming the trailer:\n%s", name, status, cu.reached, rows)
		}
	}
	if status, cu, rows := plainHostRuleRequest(t, chunked("X-Checksum")); status != http.StatusOK || !cu.reached {
		t.Errorf("POST /public/x declaring an X-Checksum trailer = %d reached=%v, want it allowed:\n%s", status, cu.reached, rows)
	}
	for _, trailer := range []string{"", "X-Original-Url"} {
		cu := captureUpstream(t, true, "ok")
		p, buf, _ := hrProxy(t, hrOpts{}, cu.srv)
		p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{{Host: hrHost, Paths: []string{"/public"}, Effect: types.HostRuleAllow}}}}
		req := httptest.NewRequest(http.MethodPost, "https://"+hrHost+"/public/x", strings.NewReader("hi"))
		if trailer != "" {
			req.Trailer = http.Header{trailer: nil}
		}
		rec := httptest.NewRecorder()
		p.serveMITMRequest(rec, req, hrHost, 443)
		refused := rec.Code == http.StatusForbidden && !cu.reached && strings.Contains(buf.String(), "trailer")
		if refused != (trailer != "") {
			t.Errorf("tunnel POST /public/x declaring trailer %q = %d reached=%v, want refused=%v:\n%s", trailer, rec.Code, cu.reached, trailer != "", buf.String())
		}
	}
}

// On a via_org rule host the organisation never sees a declared trailer, so the run's proxy refuses a
// declared override itself, with the same row, before anything reaches the organisation.
func TestViaOrgRefusesDeclaredOverrideTrailers(t *testing.T) {
	for _, trailer := range []string{"X-Original-URL", "X-Checksum"} {
		var reached atomic.Bool
		org := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached.Store(true)
			_, _ = io.Copy(io.Discard, r.Body)
		}))
		t.Cleanup(org.Close)
		p := viaOrgRunProxy(t, org, viaOrgHost, types.HostRule{Host: viaOrgHost, Effect: types.HostRuleAllow})
		rows := &lockedBuilder{b: &strings.Builder{}}
		p.sink = &decisionSink{out: rows, ch: make(chan queuedDecision, 64)}
		k := newKeptAlive(t, p, viaOrgHost)
		k.write(t, "POST /v1/messages HTTP/1.1\r\nHost: "+viaOrgHost+"\r\nTransfer-Encoding: chunked\r\nTrailer: "+trailer+"\r\n\r\n2\r\nhi\r\n0\r\n\r\n")
		status, _, err := k.answer()
		refusal := trailer != "X-Checksum"
		rows.mu.Lock()
		logged := rows.b.String()
		rows.mu.Unlock()
		refused := err == nil && status == http.StatusForbidden && !reached.Load() &&
			strings.Contains(logged, `"rule_source":"`+ruleSourceHostRule+`"`) && strings.Contains(logged, "trailer")
		if refused != refusal || (!refusal && (status != http.StatusOK || !reached.Load())) {
			t.Errorf("via_org POST declaring a %s trailer: status %d err %v organisation reached %v, want refused=%v:\n%s", trailer, status, err, reached.Load(), refusal, logged)
		}
	}
}

// TestHostRulesRefuseARuleHostOnTheSigninLane: the sign-in lane opens no connection, so a CONNECT to a rule
// host on it is refused with policy:host-rule-needs-inspection, on a container's proxy and a VM run's.
func TestHostRulesRefuseARuleHostOnTheSigninLane(t *testing.T) {
	for _, vm := range []bool{false, true} {
		rig := newSigninLaneRigFor(t, vm, func(o *Options) {
			o.Policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"site.test"},
				HostRules: []types.HostRuleSet{{Rules: []types.HostRule{{Host: "site.test", Effect: types.HostRuleAllow}}}}})
			o.MITMHosts = []string{"site.test:443"}
		})
		_, _, status := rig.connect(t, rig.signinAddr, "site.test:443", signinAuth(rig.goodCred))
		if status != http.StatusForbidden || !strings.Contains(rig.logs.String(), ruleSourceHostRuleNeedsInspection) {
			t.Errorf("vm=%v: CONNECT = %d, want 403 and a %s row", vm, status, ruleSourceHostRuleNeedsInspection)
		}
	}
}
