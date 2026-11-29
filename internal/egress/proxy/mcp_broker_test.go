// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mcpUpstream is one TLS server standing in for the control plane's credential
// resolve and the MCP server, routed by path as the git broker's fixture is.
type mcpUpstream struct {
	srv      *httptest.Server
	mu       sync.Mutex
	hits     int
	auth     string
	smuggled string
	body     []byte
	status   int
	location string
	// identity and callID are the gateway headers the last MCP call arrived with; mintBody is
	// the last gateway identity ask, answered with a token for mintAud.
	identity, callID, mintBody, mintAud string
	// credStatus, when set, is the status every credential resolve answers instead of the credential.
	credStatus int
	// mintStatus, when set, is the status every gateway identity ask answers, with mintRefusal as its body.
	mintStatus  int
	mintRefusal string
	// path is the path the last MCP call arrived on; reply, when set, is the body every MCP call is answered with.
	path, reply string
	hdr         http.Header // the headers the last MCP call arrived with
}

const mcpServerSecret = "Bearer mcp-server-secret-value"

func newMCPUpstream(t *testing.T) *mcpUpstream {
	t.Helper()
	return newMCPUpstreamOn(t, httptest.NewTLSServer)
}

// newMCPUpstreamOn is newMCPUpstream on a server newSrv starts: plain HTTP stands in for an MCP
// proxy's relay listener.
func newMCPUpstreamOn(t *testing.T, newSrv func(http.Handler) *httptest.Server) *mcpUpstream {
	t.Helper()
	u := &mcpUpstream{status: http.StatusOK}
	u.srv = newSrv(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/v1/internal/injection/") {
			if u.credStatus != 0 {
				http.Error(w, "credential unavailable", u.credStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(types.ResolvedInjection{Header: "Authorization", Value: mcpServerSecret, JTI: "j"})
			return
		}
		if r.URL.Path == "/api/v1/internal/gateway-identity" {
			b, _ := io.ReadAll(r.Body)
			u.mintBody = string(b)
			if u.mintStatus != 0 {
				w.WriteHeader(u.mintStatus)
				_, _ = io.WriteString(w, u.mintRefusal)
				return
			}
			exp := time.Now().Add(10 * time.Minute)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": gwidToken(u.mintAud, exp, 1), "expires_at": exp})
			return
		}
		u.hits++
		u.path, u.hdr = r.URL.Path, r.Header.Clone()
		u.identity, u.callID = r.Header.Get(gatewayIdentityHeader), r.Header.Get(gatewayCallIDHeader)
		w.Header().Set("X-Echo", u.identity)
		u.auth, u.smuggled = r.Header.Get("Authorization"), r.Header.Get("X-Api-Key")
		u.body, _ = io.ReadAll(r.Body)
		if u.location != "" {
			w.Header().Set("Location", u.location)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = io.WriteString(w, cmp.Or(u.reply, `{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *mcpUpstream) hitCount() int { u.mu.Lock(); defer u.mu.Unlock(); return u.hits }

// mcpToken is a harness's token in these tests, and mcpBindingFor its digest.
func mcpToken(harness string) string { return "tok-" + harness + "-0123456789abcdef0123456789abcdef" }

func mcpBindingFor(harness string, servers ...string) MCPBinding {
	sum := sha256.Sum256([]byte(mcpToken(harness)))
	return MCPBinding{Harness: harness, SHA256: hex.EncodeToString(sum[:]), Servers: servers}
}

// mcpFixture builds a proxy with three servers: linear (credentialed, on for
// both harnesses), github (on for claude-code only) and docs (in its own
// sandbox, reached at mcpRelayAddr on the relay link, on for claude-code only).
// dial records every target the transport dialled.
type mcpFixture struct {
	p       *Proxy
	buf     *bytes.Buffer
	up      *mcpUpstream
	relay   *mcpUpstream // docs's MCP proxy
	mu      sync.Mutex
	targets []string
	// route, when set, names the address a dial of target goes to instead (a test's own server); "" keeps the
	// usual one.
	route func(target string) string
}

// mcpRelayAddr and mcpRelayToken are docs's relay address and token in these tests.
const (
	mcpRelayAddr  = "10.77.0.5:3130"
	mcpRelayToken = "rly-0123456789abcdefghijklmnopqrstuvwxyzABCDEF"
)

func newMCPFixture(t *testing.T, spec types.RunPolicySpec, res resolver, urls map[string]string) *mcpFixture {
	t.Helper()
	f := &mcpFixture{up: newMCPUpstream(t), relay: newMCPUpstreamOn(t, httptest.NewServer), buf: &bytes.Buffer{}}
	if res == nil {
		res = publicResolver{}
	}
	sink := &decisionSink{out: f.buf, ch: make(chan queuedDecision, 64)}
	addr := upstreamAddr(f.up.srv)
	f.p = newProxy(Options{
		RunID: uuid.New(), Policy: CompilePolicy(spec), Sink: sink, Resolver: res,
		Dial: func(ctx context.Context, network, target string) (net.Conn, error) {
			f.mu.Lock()
			f.targets = append(f.targets, target)
			route := f.route
			f.mu.Unlock()
			if route != nil {
				if to := route(target); to != "" {
					return (&net.Dialer{}).DialContext(ctx, network, to)
				}
			}
			if target == mcpRelayAddr {
				return (&net.Dialer{}).DialContext(ctx, network, upstreamAddr(f.relay.srv))
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		ControlPlaneURL: "https://wardynd.test:8080", RunToken: newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig, ControlTLS: testInsecureTLSConfig,
	})
	grant := uuid.New()
	servers := []MCPServerConfig{
		{Key: "linear", URL: cmpURL(urls, "linear", "https://mcp.linear.test/mcp"), GrantID: &grant},
		{Key: "github", URL: cmpURL(urls, "github", "https://mcp.github.test/mcp")},
		{Key: "docs", Relay: &MCPRelayTarget{Addr: mcpRelayAddr, Token: mcpRelayToken}},
	}
	f.p.mcp = newMCPBroker(servers, []MCPBinding{
		mcpBindingFor("claude-code", "linear", "github", "docs"),
		mcpBindingFor("codex-cli", "linear"),
	})
	return f
}

func cmpURL(m map[string]string, k, def string) string {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

func (f *mcpFixture) post(t *testing.T, harnessToken, key, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := mustLocalReq(t, http.MethodPost, "/wardyn/mcp/"+harnessToken+"/"+key, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	f.p.ServeHTTP(rec, req)
	return rec
}

func (f *mcpFixture) dialled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.targets...)
}

const mcpInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

func mcpCall(id int, tool string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{}}})
	return string(b)
}

func wantDecision(t *testing.T, buf *bytes.Buffer, decision egress.Decision, source string) egress.DecisionLog {
	t.Helper()
	d := lastDecision(t, buf)
	if d.Decision != decision || d.RuleSource != source {
		t.Fatalf("decision = %s %q, want %s %q", d.Decision, d.RuleSource, decision, source)
	}
	return d
}

// TestMCPBroker_UnboundTokenRefused: a token no harness was given reaches
// nothing, and the server is never dialled.
func TestMCPBroker_UnboundTokenRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	rec := f.post(t, "tok-guessed", "linear", mcpInit)
	if rec.Code != http.StatusForbidden || f.up.hitCount() != 0 {
		t.Fatalf("status %d, upstream hits %d: want 403 and none", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPUnbound)
}

// TestMCPBroker_ServerNotEnabledForHarness: the harness is the token's, never
// what the request claims; a server not turned on for it answers 403.
func TestMCPBroker_ServerNotEnabledForHarness(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	claim := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"harness":"claude-code"}},"harness":"claude-code"}`
	rec := f.post(t, mcpToken("codex-cli"), "github", claim, "X-Wardyn-Harness", "claude-code")
	if rec.Code != http.StatusForbidden || f.up.hitCount() != 0 {
		t.Fatalf("codex on github: status %d, hits %d; want 403 and none", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPNotEnabled)
	// An unknown key is the same refusal.
	if rec := f.post(t, mcpToken("codex-cli"), "nosuch", mcpInit); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown key: status %d, want 403", rec.Code)
	}
	// The harness it is on for reaches it.
	if rec := f.post(t, mcpToken("claude-code"), "github", mcpInit); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("claude-code on github: status %d, hits %d; want 200 and one", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Allow, ruleSourceMCP)
}

// TestMCPBroker_ToolsCallDenyIsJSONRPCError: a blocked tools/call is answered
// by the broker as a JSON-RPC error, alone or in a batch, and never sent. The
// rules are the harness's own when the run carries a set per harness, and the
// run-wide rules otherwise.
func TestMCPBroker_ToolsCallDenyIsJSONRPCError(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	f.p.harnessRules = []types.HarnessToolRules{
		{Harness: "codex-cli", Default: types.ToolAllow, Rules: []types.ToolRule{{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny}}},
		{Harness: "claude-code", Default: types.ToolAllow},
	}
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(7, "delete_issue"))
	var one struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d body %q: %v", rec.Code, rec.Body, err)
	}
	if one.ID != 7 || one.Error.Code != mcpBlockedCode || one.Error.Message != mcpBlockedMessage || f.up.hitCount() != 0 {
		t.Fatalf("got %+v with %d upstream hits; want the -32001 error for id 7 and none", one, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPToolDeny)

	batch := "[" + mcpCall(1, "list_issues") + "," + mcpCall(2, "delete_issue") + "]"
	rec = f.post(t, mcpToken("codex-cli"), "linear", batch)
	var many []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &many); err != nil || len(many) != 2 || f.up.hitCount() != 0 {
		t.Fatalf("batch: %q (%v), hits %d; want two errors and none sent", rec.Body, err, f.up.hitCount())
	}
	// Another harness's set does not apply: claude-code's call is sent.
	if rec := f.post(t, mcpToken("claude-code"), "linear", mcpCall(3, "delete_issue")); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("claude-code: status %d hits %d; want it sent", rec.Code, f.up.hitCount())
	}

	// One harness: the run-wide rules decide.
	g := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny}}}, nil, nil)
	if rec := g.post(t, mcpToken("codex-cli"), "linear", mcpCall(4, "delete_issue")); !strings.Contains(rec.Body.String(), mcpBlockedMessage) || g.up.hitCount() != 0 {
		t.Fatalf("run-wide deny: %q, hits %d", rec.Body, g.up.hitCount())
	}
}

// TestMCPBroker_EncodedBodyRefused: what the broker cannot read it cannot hold
// to the rules, so it is refused rather than forwarded.
func TestMCPBroker_EncodedBodyRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, "delete_issue"), "Content-Encoding", "gzip")
	if rec.Code != http.StatusUnsupportedMediaType || f.up.hitCount() != 0 {
		t.Fatalf("gzip: status %d hits %d; want 415 and none", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPEncoding)

	for name, body := range map[string]string{
		"case-variant key": `{"jsonrpc":"2.0","id":1,"Method":"ping","method":"tools/call","params":{"name":"x"}}`,
		"not json":         `{"jsonrpc":`,
		"no tool name":     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`,
		"too large":        `{"x":"` + strings.Repeat("a", maxMCPBody) + `"}`,
	} {
		before := f.up.hitCount()
		rec := f.post(t, mcpToken("codex-cli"), "linear", body)
		if rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), `"error"`) || f.up.hitCount() != before {
			t.Errorf("%s: status %d body %.80q forwarded=%v", name, rec.Code, rec.Body, f.up.hitCount() != before)
		}
	}
}

// TestMCPBroker_DirectClientHoldCall pins the hold boundary chosen for 0.9.0:
// "Ask first" on an MCP tool is the harness's prompt, so the broker passes a
// held call, here from a client that skipped the harness. A deny is the
// broker's own and holds against the same client.
func TestMCPBroker_DirectClientHoldCall(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{
		{Tool: "mcp__linear__create_issue", Effect: types.ToolHold},
		{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny},
	}}, nil, nil)
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, "create_issue")); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("held call: status %d hits %d; want it sent (the harness asks)", rec.Code, f.up.hitCount())
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(2, "delete_issue")); !strings.Contains(rec.Body.String(), mcpBlockedMessage) || f.up.hitCount() != 1 {
		t.Fatalf("denied call: %q hits %d; want refused", rec.Body, f.up.hitCount())
	}
}

// TestMCPBroker_CredentialAddedAndSandboxCredentialStripped: the server's
// credential is the broker's, resolved from its grant; a credential the
// sandbox sent is never forwarded.
func TestMCPBroker_CredentialAddedAndSandboxCredentialStripped(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	f.post(t, mcpToken("codex-cli"), "linear", mcpInit, "Authorization", "Bearer smuggled", "X-Api-Key", "smuggled")
	if f.up.auth != mcpServerSecret || f.up.smuggled != "" {
		t.Fatalf("upstream saw Authorization %q, X-Api-Key %q", f.up.auth, f.up.smuggled)
	}
	// A server with no grant gets no credential.
	f.post(t, mcpToken("claude-code"), "github", mcpInit, "Authorization", "Bearer smuggled")
	if f.up.auth != "" {
		t.Fatalf("credential-less server saw Authorization %q", f.up.auth)
	}
}

// TestMCPBroker_CredentialNotInGenericInjector: a config that hands an MCP
// server's host to the generic injector is refused at load.
func TestMCPBroker_CredentialNotInGenericInjector(t *testing.T) {
	grant := uuid.New()
	cfg := Config{RunID: uuid.New(), ControlPlaneURL: "http://127.0.0.1:8080", RunToken: "t",
		MCPServers: []MCPServerConfig{{Key: "linear", URL: "https://mcp.linear.test/mcp", GrantID: &grant}},
		Injection:  []InjectionConfig{{GrantID: grant, InjectionRule: egress.InjectionRule{Host: "MCP.linear.test.", Header: "Authorization"}}}}
	if err := cfg.applyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "MCP broker's alone") {
		t.Fatalf("want the injection refusal, got %v", err)
	}
	cfg.Injection = nil
	if err := cfg.applyDefaultsAndValidate(); err != nil {
		t.Fatalf("without the rule: %v", err)
	}
}

// TestMCPBroker_DirectOriginDeniedEvenWhenHostAllowedElsewhere: while the
// server is attached its host is reached only through the broker, though the
// policy and a second component both allow it.
func TestMCPBroker_DirectOriginDeniedEvenWhenHostAllowedElsewhere(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{AllowedDomains: []string{"mcp.linear.test", "mcp.linear.test:443", "api.other.test"}}, nil, nil)
	// Plain lane.
	req := httptest.NewRequest(http.MethodPost, "http://mcp.linear.test/mcp", strings.NewReader(mcpCall(1, "delete_issue")))
	rec := httptest.NewRecorder()
	f.p.ServeHTTP(rec, req)
	if rec.Code < 400 || f.up.hitCount() != 0 {
		t.Fatalf("plain lane: status %d hits %d; want refused", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPDirect)
	// CONNECT.
	if d, _, _ := f.p.evaluate(context.Background(), "mcp.linear.test", 443, http.MethodConnect, ""); d != egress.Deny {
		t.Fatalf("CONNECT decision %s, want deny", d)
	}
	// Another allowed host is untouched.
	if d, _, _ := f.p.evaluate(context.Background(), "api.other.test", 443, http.MethodConnect, ""); d != egress.Allow {
		t.Fatalf("other host decision %s, want allow", d)
	}
}

// A harness that ignores NO_PROXY sends its broker address through the forward lane as an absolute-form
// request: the record carries the broker's redacted path, never the token.
func TestMCPBroker_ForwardLaneRecordNeverCarriesTheToken(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	tok := mcpToken("claude-code")
	req := httptest.NewRequest(http.MethodPost, "http://wardyn-proxy.test:3128/wardyn/mcp/"+tok+"/linear", strings.NewReader(mcpInit))
	rec := httptest.NewRecorder()
	f.p.ServeHTTP(rec, req)
	if strings.Contains(f.buf.String(), tok) {
		t.Fatalf("the harness's MCP token reached a decision record: %s", f.buf.String())
	}
	if d := lastDecision(t, f.buf); d.Request.Path != mcpRedactedPath("claude-code", "linear") {
		t.Fatalf("path = %q, want the broker's redacted form", d.Request.Path)
	}
}

// mcpResolver answers per host and per call, counting the calls.
type mcpResolver struct {
	mu     sync.Mutex
	answer func(host string, n int) []net.IP
	calls  map[string]int
}

func (c *mcpResolver) LookupIP(host string) ([]net.IP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[host]++
	return c.answer(host, c.calls[host]), nil
}

func privateAnswer(_ string, _ int) []net.IP { return ips("10.0.0.5") }

// TestMCPBroker_DNSToPrivateRefused: a server name that resolves into private
// space is refused by the guarded transport and never dialled. The name is
// localhost, which an unguarded transport would reach.
func TestMCPBroker_DNSToPrivateRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, &mcpResolver{answer: privateAnswer}, nil)
	f.p.mcp.servers["linear"].url = "https://localhost:" + portOf(t, f.up.srv) + "/mcp"
	f.p.mcp.servers["linear"].host, f.p.mcp.servers["linear"].port = "localhost", atoiPort(t, f.up.srv)
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit)
	if rec.Code != http.StatusBadGateway || f.up.hitCount() != 0 {
		t.Fatalf("status %d hits %d; want 502 and none", rec.Code, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, "builtin:private-ip")
}

func portOf(t *testing.T, s *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(upstreamAddr(s))
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func atoiPort(t *testing.T, s *httptest.Server) int {
	_, port := splitHostPort(upstreamAddr(s), 0)
	return port
}

// TestMCPBroker_PrivateLiteralRefused: a server URL naming a private or
// loopback literal, in canonical or non-canonical spelling, is refused before
// any dial.
func TestMCPBroker_PrivateLiteralRefused(t *testing.T) {
	for _, u := range []string{
		"https://10.0.0.5/mcp", "https://127.0.0.1/mcp", "https://[fd00::1]/mcp", "https://169.254.169.254/mcp",
		"https://0x7f000001/mcp", "https://2130706433/mcp", "https://127.1/mcp", "https://012.0.0.5/mcp",
	} {
		f := newMCPFixture(t, types.RunPolicySpec{}, nil, map[string]string{"linear": u})
		rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit)
		if rec.Code < 400 || f.up.hitCount() != 0 || len(f.dialled()) != 0 {
			t.Errorf("%s: status %d hits %d dials %v; want refused before any dial", u, rec.Code, f.up.hitCount(), f.dialled())
			continue
		}
		if d := lastDecision(t, f.buf); d.Decision != egress.Deny || d.RuleSource != "builtin:private-ip" {
			t.Errorf("%s: decision %s %q", u, d.Decision, d.RuleSource)
		}
	}
}

// TestMCPBroker_RebindingPinned: the dial goes to the address the guard
// vetted, never a second resolve; a name that answers private next time is
// refused next time.
func TestMCPBroker_RebindingPinned(t *testing.T) {
	res := &mcpResolver{answer: func(host string, n int) []net.IP {
		if host == "mcp.linear.test" && n > 1 {
			return ips("10.0.0.5")
		}
		return ips("93.184.216.34")
	}}
	f := newMCPFixture(t, types.RunPolicySpec{}, res, nil)
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit); rec.Code != http.StatusOK {
		t.Fatalf("first: status %d %q", rec.Code, rec.Body)
	}
	if got := f.dialled(); len(got) == 0 || got[len(got)-1] != "93.184.216.34:443" || res.calls["mcp.linear.test"] != 1 {
		t.Fatalf("dials %v after %d resolves; want the pinned public address from one resolve", got, res.calls["mcp.linear.test"])
	}
	// The proxy reuses an answer for dnsCacheTTL: the rebound one is looked up once that has passed, which an
	// empty cache over the same resolver stands for.
	f.p.res = newCachedResolver(res, time.Now)
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit); rec.Code != http.StatusBadGateway || f.up.hitCount() != 1 {
		t.Fatalf("rebound: status %d hits %d; want 502", rec.Code, f.up.hitCount())
	}
	for _, d := range f.dialled() {
		if strings.HasPrefix(d, "10.") {
			t.Fatalf("dialled the rebound address %s", d)
		}
	}
}

// TestMCPBroker_RedirectToPrivateRefused: a redirect is refused, never
// followed, wherever it points.
func TestMCPBroker_RedirectToPrivateRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	f.up.status, f.up.location = http.StatusFound, "https://10.0.0.5/mcp"
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit)
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Location") != "" || f.up.hitCount() != 1 {
		t.Fatalf("status %d location %q hits %d; want 502, no Location, one hit", rec.Code, rec.Header().Get("Location"), f.up.hitCount())
	}
	for _, d := range f.dialled() {
		if strings.HasPrefix(d, "10.") {
			t.Fatalf("dialled the redirect target %s", d)
		}
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPRedirect)
}

// TestMCPBroker_ConfiguredUpstreamUnchanged: under an operator upstream the
// broker CONNECTs the server by name through it, as the git broker does.
func TestMCPBroker_ConfiguredUpstreamUnchanged(t *testing.T) {
	fu := startFakeUpstream(t)
	up, err := parseUpstreamProxy("http://" + fu.addr())
	if err != nil {
		t.Fatal(err)
	}
	buf := &bytes.Buffer{}
	p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}),
		Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 8)}, Resolver: publicResolver{}, Upstream: up})
	p.mcp = newMCPBroker([]MCPServerConfig{{Key: "linear", URL: "https://mcp.linear.test/mcp"}}, []MCPBinding{mcpBindingFor("codex-cli", "linear")})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/mcp/"+mcpToken("codex-cli")+"/linear", strings.NewReader(mcpInit)))
	if got, _ := fu.snapshot(); got != "CONNECT mcp.linear.test:443" {
		t.Fatalf("corp proxy saw %q, want CONNECT mcp.linear.test:443", got)
	}
}

// TestMCPBroker_TokenNeverLogged: no record of a broker request — decision
// rows, the sidecar's own log, a refusal or an error body — carries the token,
// on success, both 403s, a blocked call or an upstream error.
func TestMCPBroker_TokenNeverLogged(t *testing.T) {
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny}}}, nil, nil)
	unbound := "tok-unbound-secret-0123456789abcdef"
	var bodies []string
	for _, c := range []struct{ tok, key, body string }{
		{mcpToken("codex-cli"), "linear", mcpInit},                    // success
		{unbound, "linear", mcpInit},                                  // 403 unbound
		{mcpToken("codex-cli"), "github", mcpInit},                    // 403 not enabled
		{mcpToken("codex-cli"), "linear", mcpCall(1, "delete_issue")}, // -32001
	} {
		bodies = append(bodies, f.post(t, c.tok, c.key, c.body).Body.String())
	}
	// An upstream error: the server's address no longer answers.
	f.up.srv.Close()
	bodies = append(bodies, f.post(t, mcpToken("codex-cli"), "linear", mcpInit).Body.String())

	records := f.buf.String()
	redacted, attributed := 0, false
	for _, line := range strings.Split(strings.TrimSpace(records), "\n") {
		var d egress.DecisionLog
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(d.Request.Path, "/wardyn/mcp/<redacted") {
			redacted++
		}
		attributed = attributed || d.Request.Path == "/wardyn/mcp/<redacted:codex-cli>/linear"
	}
	for _, tok := range []string{mcpToken("codex-cli"), unbound} {
		for name, text := range map[string]string{"decision rows": records, "sidecar log": logBuf.String(), "bodies": strings.Join(bodies, "\n")} {
			if strings.Contains(text, tok) {
				t.Errorf("%s carry a token", name)
			}
		}
	}
	if redacted != 5 || !attributed {
		t.Fatalf("decision rows lack the redacted, attributed path:\n%s", records)
	}
}

// TestMCPBroker_HarnessNormalisedNameBlocked: a Block written as a harness
// shows the tool is enforced on the tool's wire name. Claude Code shows
// admin.delete as admin_delete; Codex CLI's code mode, which keeps no "-", shows
// admin-purge as admin_purge.
func TestMCPBroker_HarnessNormalisedNameBlocked(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{
		{Tool: "mcp__linear__admin_delete", Effect: types.ToolDeny},
		{Tool: "mcp__linear__admin_purge", Effect: types.ToolDeny},
	}}, nil, nil)
	for _, tool := range []string{"admin.delete", "admin-purge"} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, tool)); !strings.Contains(rec.Body.String(), mcpBlockedMessage) || f.up.hitCount() != 0 {
			t.Fatalf("%s: %q, hits %d; want blocked", tool, rec.Body, f.up.hitCount())
		}
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(2, "admin.list")); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("unblocked tool: status %d hits %d", rec.Code, f.up.hitCount())
	}
}

// TestMCPBroker_DuplicateKeysRefused: a body that gives method, params or name
// twice is refused, since a server reading the first would see a call the
// broker did not check.
func TestMCPBroker_DuplicateKeysRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny}}}, nil, nil)
	for name, body := range map[string]string{
		"method": `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping","params":{"name":"delete_issue"}}`,
		"params": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_issue"},"params":{"name":"ok"}}`,
		"name":   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_issue","name":"ok"}}`,
	} {
		rec := f.post(t, mcpToken("codex-cli"), "linear", body)
		if !strings.Contains(rec.Body.String(), "ambiguous key") || f.up.hitCount() != 0 {
			t.Errorf("duplicate %s: %q forwarded=%v", name, rec.Body, f.up.hitCount() != 0)
		}
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, "list_issues")); rec.Code != http.StatusOK {
		t.Fatalf("plain call: %d", rec.Code)
	}
}

// TestMCPBroker_TrailingDataRefused: a single message must be the whole body.
// A second value after it would reach a server that reads a stream of values
// without the broker having checked it; whitespace after it is fine.
func TestMCPBroker_TrailingDataRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__linear__delete_issue", Effect: types.ToolDeny}}}, nil, nil)
	for name, body := range map[string]string{
		"concatenated objects": mcpCall(1, "list_issues") + mcpCall(2, "delete_issue"),
		"trailing garbage":     mcpCall(1, "list_issues") + " xyz",
	} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", body); !strings.Contains(rec.Body.String(), `"error"`) || f.up.hitCount() != 0 {
			t.Errorf("%s: %q forwarded=%v", name, rec.Body, f.up.hitCount() != 0)
		}
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, "list_issues")+" \n\t"); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("trailing whitespace: status %d hits %d; want forwarded", rec.Code, f.up.hitCount())
	}
}

// TestMCPBroker_ClaudeAstralNameBlocked: Claude Code shows a character outside
// the Basic Multilingual Plane as two underscores (one per UTF-16 code unit), and
// a Block written that way holds.
func TestMCPBroker_ClaudeAstralNameBlocked(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__linear__admin__delete", Effect: types.ToolDeny}}}, nil, nil)
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(1, "admin\U0001F600delete")); !strings.Contains(rec.Body.String(), mcpBlockedMessage) || f.up.hitCount() != 0 {
		t.Fatalf("%q hits %d; want blocked", rec.Body, f.up.hitCount())
	}
}

// withMCPGatewayRoute gives the fixture's linear server a gateway identity route, as dispatch seals one.
func withMCPGatewayRoute(f *mcpFixture, key, path string) {
	rt := GatewayIdentityRoute{Host: "mcp.linear.test", Port: 443, PathPrefix: path, MCPKey: key, Audience: gwidAudience}
	f.p.gatewayRoutes = []GatewayIdentityRoute{rt}
	f.p.gatewayHolders = map[string]*gatewayTokenHolder{rt.holderKey(): {mcpKey: key, audience: gwidAudience, timeout: 5 * time.Second}}
	f.p.maskKey = uuid.New()
}

// An organisation MCP server with a route is sent the minted token in place of whatever the sandbox
// put in the header, asked for by server key, and an echo of the token in the answer is masked.
func TestMCPBroker_GatewayIdentityAttachedAndEchoMasked(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{AllowedDomains: []string{"mcp.linear.test", "mcp.github.test"}}, nil, nil)
	t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
	withMCPGatewayRoute(f, "linear", "/mcp")
	f.up.mintAud = gwidAudience
	rec := f.post(t, mcpToken("claude-code"), "linear", mcpInit, gatewayIdentityHeader, gwidForged, gatewayCallIDHeader, gwidCallID)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	f.up.mu.Lock()
	defer f.up.mu.Unlock()
	if f.up.mintBody != `{"mcp_server":"linear"}` {
		t.Errorf("mint body = %s, want the server key alone", f.up.mintBody)
	}
	if f.up.identity == "" || f.up.identity == gwidForged || strings.Count(f.up.identity, ".") != 2 {
		t.Errorf("the server got identity %q, want the minted token", f.up.identity)
	}
	if f.up.callID == "" || f.up.callID == gwidCallID {
		t.Errorf("the server got call id %q, want a fresh one", f.up.callID)
	}
	if f.up.auth != mcpServerSecret {
		t.Errorf("the server's own credential = %q, want it kept", f.up.auth)
	}
	if got := rec.Header().Get("X-Echo"); strings.Contains(got, f.up.identity) {
		t.Errorf("the echoed token reached the sandbox: %q", got)
	}
	if strings.Contains(rec.Body.String(), f.up.identity) {
		t.Errorf("the body holds the token: %q", rec.Body)
	}
}

// A server with no route of its own, on the host and port of another destination's identity route, is not
// sent, and a call to it that approve_each holds is not put to a person first: there the proxy sends only
// what carries the token. REVERT PROOF: without the check in handleMCPBroker the server gets its credential
// and the call id, and no token; with the check after holdApproveEach a person is asked about the call.
func TestMCPBroker_ServerOnAnotherRoutesHostIsNotSent(t *testing.T) {
	f, cp := newEachFixture(t)
	t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
	withMCPGatewayRoute(f, "linear", "/mcp")
	f.p.gatewayRoutes[0] = GatewayIdentityRoute{Host: "mcp.linear.test", Port: 443, PathPrefix: "/v1", ProviderID: "prov-1", Audience: gwidAudience}
	for _, body := range []string{mcpInit, eachCall(1, "delete_issue", `{"id":"ENG-1"}`)} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", body); rec.Code != http.StatusBadRequest {
			t.Errorf("status %d, want 400: %s", rec.Code, rec.Body)
		}
	}
	if rows := strings.Count(f.buf.String(), "outside every route here (provider prov-1, path prefix /v1)"); f.up.hitCount() != 0 || cp.count() != 0 || rows != 2 {
		t.Fatalf("%d upstream hits, %d approvals asked, %d rows that name the route; want none, none and 2: %s", f.up.hitCount(), cp.count(), rows, f.buf)
	}
	// No dial at all: the server's credential was not resolved and no identity was minted.
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.targets) != 0 || f.up.mintBody != "" || strings.Contains(f.buf.String(), "mcp-server-secret-value") || strings.Contains(f.buf.String(), mcpToken("codex-cli")) {
		t.Fatalf("dials %v, mint %q, or a credential in the rows: %s", f.targets, f.up.mintBody, f.buf)
	}
}

// The same when the other destination's route covers the server's path (a whole-host route, or one on
// the server's own path): refused before the body is read, so no person is asked about the call and the
// server's credential is not resolved. REVERT PROOF: without the check in handleMCPBroker the held call
// asks a person, and the initialize resolves the credential before forward refuses it.
func TestMCPBroker_ServerUnderAnotherRoutesPathIsNotHeld(t *testing.T) {
	for _, prefix := range []string{"", "/mcp"} {
		f, cp := newEachFixture(t)
		t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
		withMCPGatewayRoute(f, "linear", "/mcp")
		f.p.gatewayRoutes[0] = GatewayIdentityRoute{Host: "mcp.linear.test", Port: 443, PathPrefix: prefix, ProviderID: "prov-1", Audience: gwidAudience}
		for _, body := range []string{mcpInit, eachCall(1, "delete_issue", `{"id":"ENG-1"}`)} {
			if rec := f.post(t, mcpToken("codex-cli"), "linear", body); rec.Code != http.StatusBadGateway {
				t.Errorf("prefix %q: status %d, want 502: %s", prefix, rec.Code, rec.Body)
			}
		}
		f.mu.Lock()
		if f.up.hitCount() != 0 || cp.count() != 0 || len(f.targets) != 0 {
			t.Errorf("prefix %q: %d upstream hits, %d approvals asked, dials %v; want none of them", prefix, f.up.hitCount(), cp.count(), f.targets)
		}
		f.mu.Unlock()
	}
}

// A server the route does not cover (the github server, another host) gets the call id and no token, and
// a run's other server is not asked for one.
func TestMCPBroker_GatewayIdentityOnlyOnItsOwnRoute(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{AllowedDomains: []string{"mcp.linear.test", "mcp.github.test"}}, nil, nil)
	t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
	withMCPGatewayRoute(f, "linear", "/mcp")
	f.up.mintAud = gwidAudience
	if rec := f.post(t, mcpToken("claude-code"), "github", mcpInit, gatewayIdentityHeader, gwidForged); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	f.up.mu.Lock()
	defer f.up.mu.Unlock()
	if f.up.identity != "" || f.up.mintBody != "" || f.up.callID == "" {
		t.Errorf("github got identity %q, call id %q; mint asked %q", f.up.identity, f.up.callID, f.up.mintBody)
	}
}

// A route that is not the server's own (another server's key on its path) refuses the call and sends nothing.
func TestMCPBroker_GatewayIdentityForeignRouteRefused(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{AllowedDomains: []string{"mcp.linear.test", "mcp.github.test"}}, nil, nil)
	t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
	withMCPGatewayRoute(f, "other", "/mcp")
	if rec := f.post(t, mcpToken("claude-code"), "linear", mcpInit); rec.Code != http.StatusBadGateway || f.up.hitCount() != 0 {
		t.Fatalf("status %d, %d hits: want a refusal before the server", rec.Code, f.up.hitCount())
	}
}

// A mint the control plane answers for another audience stops the call: the second layer of audience binding holds on MCP too.
func TestMCPBroker_GatewayIdentityWrongAudienceNotSent(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{AllowedDomains: []string{"mcp.linear.test", "mcp.github.test"}}, nil, nil)
	t.Cleanup(func() { procRegistry.Evict(f.p.maskKey) })
	withMCPGatewayRoute(f, "linear", "/mcp")
	f.up.mintAud = "https://elsewhere.test/"
	if rec := f.post(t, mcpToken("claude-code"), "linear", mcpInit); rec.Code != http.StatusBadGateway || f.up.hitCount() != 0 {
		t.Fatalf("status %d, %d hits: want the call not sent", rec.Code, f.up.hitCount())
	}
}

// TestMCPBrokerRefusalsRemoteAndRelay runs the broker's refusals over both kinds of server: a
// remote one (linear, github) and one in its own sandbox (docs, on the relay link). Each is
// refused, recorded and never sent the same way, since every check runs before the send.
func TestMCPBrokerRefusalsRemoteAndRelay(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":{"pad":"` + strings.Repeat("a", maxMCPBody) + `"}}}`
	cases := []struct {
		name       string
		harness    string
		key        func(remote bool) string
		method     string
		body       string
		hdr        []string
		wantStatus int
		wantSource string
		wantBody   string
	}{
		{"unbound", "nobody", serverOf("linear", "docs"), http.MethodPost, mcpInit, nil, http.StatusForbidden, ruleSourceMCPUnbound, ""},
		{"not enabled", "codex-cli", serverOf("github", "docs"), http.MethodPost, mcpInit, nil, http.StatusForbidden, ruleSourceMCPNotEnabled, ""},
		{"method", "claude-code", serverOf("linear", "docs"), http.MethodPut, mcpInit, nil, http.StatusMethodNotAllowed, ruleSourceMCPRequest, ""},
		{"encoding", "claude-code", serverOf("linear", "docs"), http.MethodPost, mcpInit, []string{"Content-Encoding", "gzip"}, http.StatusUnsupportedMediaType, ruleSourceMCPEncoding, ""},
		{"over 1 MiB", "claude-code", serverOf("linear", "docs"), http.MethodPost, big, nil, http.StatusRequestEntityTooLarge, ruleSourceMCPRequest, ""},
		{"ambiguous keys", "claude-code", serverOf("linear", "docs"), http.MethodPost, `{"jsonrpc":"2.0","id":1,"Method":"tools/call","method":"tools/list","params":{"name":"x"}}`, nil, http.StatusOK, ruleSourceMCPRequest, "-32700"},
		{"raw name denied", "claude-code", serverOf("linear", "docs"), http.MethodPost, mcpCall(1, "drop"), nil, http.StatusOK, ruleSourceMCPToolDeny, mcpBlockedMessage},
		{"Claude Code name denied", "claude-code", serverOf("linear", "docs"), http.MethodPost, mcpCall(1, "rm all"), nil, http.StatusOK, ruleSourceMCPToolDeny, mcpBlockedMessage},
		{"code-mode name denied", "claude-code", serverOf("linear", "docs"), http.MethodPost, mcpCall(1, "rm.all"), nil, http.StatusOK, ruleSourceMCPToolDeny, mcpBlockedMessage},
		{"batch refused whole", "claude-code", serverOf("linear", "docs"), http.MethodPost, "[" + mcpCall(1, "list") + "," + mcpCall(2, "drop") + "]", nil, http.StatusOK, ruleSourceMCPToolDeny, `"id":1`},
	}
	for _, remote := range []bool{true, false} {
		for _, c := range cases {
			key := c.key(remote)
			t.Run(fmt.Sprintf("%s/%s", key, c.name), func(t *testing.T) {
				rules := []types.ToolRule{
					{Tool: "mcp__" + key + "__drop", Effect: types.ToolDeny},
					{Tool: "mcp__" + key + "__rm_all", Effect: types.ToolDeny},
				}
				f := newMCPFixture(t, types.RunPolicySpec{ToolRules: rules}, nil, nil)
				req := mustLocalReq(t, c.method, "/wardyn/mcp/"+mcpToken(c.harness)+"/"+key, strings.NewReader(c.body))
				for i := 0; i+1 < len(c.hdr); i += 2 {
					req.Header.Set(c.hdr[i], c.hdr[i+1])
				}
				rec := httptest.NewRecorder()
				f.p.ServeHTTP(rec, req)
				if rec.Code != c.wantStatus || !strings.Contains(rec.Body.String(), c.wantBody) {
					t.Fatalf("answer %d %.200q, want %d containing %q", rec.Code, rec.Body.String(), c.wantStatus, c.wantBody)
				}
				d := wantDecision(t, f.buf, egress.Deny, c.wantSource)
				if strings.Contains(d.Request.Path, mcpToken(c.harness)) || strings.Contains(d.Request.Path, mcpRelayToken) {
					t.Fatalf("row path %q carries a token", d.Request.Path)
				}
				if f.up.hitCount()+f.relay.hitCount() != 0 || len(f.dialled()) != 0 {
					t.Fatalf("hits %d+%d, dialled %v; want nothing sent", f.up.hitCount(), f.relay.hitCount(), f.dialled())
				}
			})
		}
	}
}

func serverOf(remote, relay string) func(bool) string {
	return func(r bool) string {
		if r {
			return remote
		}
		return relay
	}
}

// TestMCPBrokerApproveEachAndListFilterRemoteAndRelay: an approve_each call is held, then sent
// once, and a blocked tool is left out of a tool list, for a remote server and a relay server alike.
func TestMCPBrokerApproveEachAndListFilterRemoteAndRelay(t *testing.T) {
	for _, key := range []string{"linear", "docs"} {
		t.Run(key+"/approve_each", func(t *testing.T) {
			f, cp := newEachFixture(t, types.ToolRule{Tool: "mcp__" + key + "__delete_issue", Effect: types.ToolApproveEach})
			cp.approveOnPoll = 1
			up := map[string]*mcpUpstream{"linear": f.up, "docs": f.relay}[key]
			rec := f.post(t, mcpToken("claude-code"), key, eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
			if rec.Code != http.StatusOK || up.hitCount() != 1 || cp.count() != 1 {
				t.Fatalf("answer %d %q, hits %d, rows %d; want one approval and one send", rec.Code, rec.Body.String(), up.hitCount(), cp.count())
			}
			if d := findDecision(t, f.buf, ruleSourceMCPApproved); d.Decision != egress.Allow || d.ApprovalID == nil {
				t.Fatalf("approved row %+v", d)
			}
		})
		t.Run(key+"/list filter", func(t *testing.T) {
			f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__" + key + "__delete_issue", Effect: types.ToolDeny}}}, nil, nil)
			up := map[string]*mcpUpstream{"linear": f.up, "docs": f.relay}[key]
			up.reply = `{"jsonrpc":"2.0","id":3,"result":{"tools":[{"name":"list_issues"},{"name":"delete_issue"}]}}`
			rec := f.post(t, mcpToken("claude-code"), key, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "delete_issue") || !strings.Contains(rec.Body.String(), "list_issues") {
				t.Fatalf("answer %d %q, want list_issues alone", rec.Code, rec.Body.String())
			}
			if d := findDecision(t, f.buf, "brokered:mcp:list-filtered"); d.Cause != "hid 1 of 2 tools" {
				t.Fatalf("list row cause %q", d.Cause)
			}
		})
	}
}
