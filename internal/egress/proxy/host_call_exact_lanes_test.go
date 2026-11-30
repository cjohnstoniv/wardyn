// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// An exact request (host_call_exact.go) on every lane that can carry one: the plain lane, the terminated (MITM)
// lane, the kubectl API door with its own transport, a brokered route and the via_org engine. Each lane runs the
// same cases against an upstream that echoes the SHA-256, length and count of what it received and counts the
// connections made to it, with a fake control plane (hcCP) standing in for wardynd. The unit tables are
// host_call_exact_test.go and host_call_exact_send_test.go; these cases drive the real lane around them.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	hxlWarm     = "/warm"
	hxlMintPath = "/api/v1/internal/credentials/mint"
	hxlKubeHold = "/api/v1/namespaces/team-a/configmaps"
	hxlKubeWarm = "/api/v1/namespaces/team-a/pods"
	hxlGitHost  = "gitlab.com"
	hxlGitRepo  = "/org/repo.git"
	hxlGitPost  = "/wardyn/git/" + hxlGitHost + hxlGitRepo + "/git-upload-pack"
	hxlGitGet   = "/wardyn/git/" + hxlGitHost + hxlGitRepo + "/info/refs?service=git-upload-pack"
	hxlGitWarm  = "/wardyn/git/" + hxlGitHost + "/org/other.git/info/refs?service=git-upload-pack"
)

// hxlSeen is one request the lane upstream received, as it arrived.
type hxlSeen struct {
	method, path, remote string
	length, te           []string
	n                    int
	sha                  string
}

// hxlUp is the lane upstream: it reads each body, records its SHA-256 and length, and answers "sha length count", the
// count being the requests it has received. With drop set it reads the body, records it and closes the connection
// unanswered. A mint request (the brokered lane's credential) is answered and not counted.
type hxlUp struct {
	srv   *httptest.Server
	caPEM []byte // the CA its TLS leaves are signed by; empty for a plain server
	drop  atomic.Bool
	mu    sync.Mutex
	seen  []hxlSeen
}

func newHXLUp(t *testing.T, withTLS bool) *hxlUp {
	t.Helper()
	u := &hxlUp{}
	u.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == hxlMintPath {
			_, _ = io.Copy(io.Discard, r.Body)
			exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			_, _ = io.WriteString(w, `{"kind":"git_pat","token":"T","username":"oauth2","jti":"j","expires_at":"`+exp+`"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		sum := hxSum(b)
		u.mu.Lock()
		u.seen = append(u.seen, hxlSeen{r.Method, r.URL.Path, r.RemoteAddr, r.Header.Values("Content-Length"), r.TransferEncoding, len(b), sum})
		n := len(u.seen)
		u.mu.Unlock()
		if u.drop.Load() {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.Close()
			}
			return
		}
		_, _ = fmt.Fprintf(w, "%s %d %d", sum, len(b), n)
	}))
	if withTLS {
		certPEM, keyPEM := genTestCA(t)
		ca, err := newCertAuthority(certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		u.caPEM = certPEM
		u.srv.TLS = &tls.Config{GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) { return ca.leafFor(h.ServerName) }}
		u.srv.StartTLS()
	} else {
		u.srv.Start()
	}
	t.Cleanup(u.srv.Close)
	return u
}

func (u *hxlUp) addr() string { return upstreamAddr(u.srv) }

// received is every request the upstream counted, in order.
func (u *hxlUp) received() []hxlSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]hxlSeen(nil), u.seen...)
}

// echo is what the upstream answers for body when it is the count'th request it received.
func hxlEcho(body []byte, count int) string {
	return fmt.Sprintf("%s %d %d", hxSum(body), len(body), count)
}

// hxlJSON is a JSON body of exactly n bytes (n at least 9), so every lane's own body checks accept it.
func hxlJSON(n int, tag string) []byte {
	b := []byte(`{"k":"` + tag)
	b = append(b, bytes.Repeat([]byte("x"), n-len(b)-2)...)
	return append(b, '"', '}')
}

// hxlReq is a request a lane is driven with; a nil body sends none. chunked gives the body no declared length.
type hxlReq struct {
	method, path string
	body         []byte
	chunked      bool
}

// hxlRes is what the client of a lane got: a status and body, or the error that stopped it.
type hxlRes struct {
	status int
	body   string
	err    error
}

// hxlRig is one lane around a proxy with one control plane and one upstream. send drives a request through the lane
// and blocks until it is answered, so a held request is sent from a goroutine (start).
type hxlRig struct {
	name            string
	p               *Proxy // the proxy whose exact slots the lane takes
	cp              *hcCP
	up              *hxlUp
	host            string // the destination the lane's policy names
	conns           func() int
	send            func(ctx context.Context, r hxlReq) hxlRes
	post, get, warm string  // the exact POST's path, the exact GET's and an ordinary GET's
	log             *hxlLog // the decision rows of a lane reached over a connection, whose client may see its end
	ctx             context.Context
	wg              sync.WaitGroup
}

// hxlCall is a request in flight.
type hxlCall struct{ done chan hxlRes }

func (g *hxlRig) start(r hxlReq) *hxlCall { return hxlStart(g.ctx, &g.wg, g.send, r) }

// hxlStart sends r on send in a goroutine that wg counts.
func hxlStart(ctx context.Context, wg *sync.WaitGroup, send func(context.Context, hxlReq) hxlRes, r hxlReq) *hxlCall {
	c := &hxlCall{done: make(chan hxlRes, 1)}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.done <- send(ctx, r)
	}()
	return c
}

func (c *hxlCall) result(t *testing.T) hxlRes {
	t.Helper()
	select {
	case r := <-c.done:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the request was never answered")
		return hxlRes{}
	}
}

// stillHeld reports that the request has not been answered after a wait long enough for a send to have happened.
func (c *hxlCall) stillHeld() bool {
	select {
	case r := <-c.done:
		c.done <- r
		return false
	case <-time.After(150 * time.Millisecond):
		return true
	}
}

// hxlLog is a proxy's decision rows as the sink mirrors them, readable while the proxy still writes.
type hxlLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *hxlLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// count is how many times s appears in the rows so far.
func (l *hxlLog) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), s)
}

// hxlWatch points p's decision mirror at a log the test can read.
func hxlWatch(p *Proxy) *hxlLog {
	l := &hxlLog{}
	p.sink.outMu.Lock()
	p.sink.out = l
	p.sink.outMu.Unlock()
	return l
}

// hxlIsReset reports a transport error of a connection that was made and then ended by the peer: a reset, a broken
// pipe or an end of stream. A dial or TLS failure is none of these.
func hxlIsReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// hxlNewProxy is a proxy for o with a control plane that approves every raise. Its cleanup waits for every exact
// slot of the process to be given back.
func hxlNewProxy(t *testing.T, o Options) (*Proxy, *hcCP) {
	t.Helper()
	o.RunID = uuid.New()
	o.Sink = &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)}
	o.Resolver = publicResolver{}
	p := newProxy(o)
	cp := newHCCP(t, p)
	cp.newState = types.ApprovalApproved
	t.Cleanup(func() {
		p.transport.CloseIdleConnections()
		hcWait(t, "every exact slot given back", func() bool { return len(exactProcessSlots) == 0 })
	})
	return p, cp
}

// hxlFinish ends a rig's setup: its requests run under the test's context, and the test ends only after they have.
func hxlFinish(t *testing.T, g *hxlRig) *hxlRig {
	t.Helper()
	g.ctx = t.Context()
	t.Cleanup(g.wg.Wait)
	return g
}

// hxlClientReq is r as a client sends it to target: chunked when r says so, else with its length.
func hxlClientReq(ctx context.Context, r hxlReq, target string) (*http.Request, error) {
	var body io.Reader
	if r.body != nil {
		body = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, body)
	if err != nil {
		return nil, err
	}
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
		if r.chunked {
			req.Body, req.ContentLength, req.GetBody = io.NopCloser(bytes.NewReader(r.body)), -1, nil
		}
	}
	return req, nil
}

// hxlServerReq is r as a handler receives it from a connection to authority: origin form, with no scheme or host in
// its URL.
func hxlServerReq(ctx context.Context, r hxlReq, authority string) *http.Request {
	var body io.Reader
	if r.body != nil {
		body = bytes.NewReader(r.body)
	}
	req := httptest.NewRequestWithContext(ctx, r.method, r.path, body)
	req.URL.Scheme, req.URL.Host, req.Host = "", "", authority
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
		if r.chunked {
			req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
		}
	}
	return req
}

func hxlRead(resp *http.Response, err error) hxlRes {
	if err != nil {
		return hxlRes{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, rerr := io.ReadAll(resp.Body)
	return hxlRes{status: resp.StatusCode, body: string(b), err: rerr}
}

func hxlRecorded(rec *httptest.ResponseRecorder) hxlRes {
	return hxlRes{status: rec.Code, body: rec.Body.String()}
}

// hxlPlain is the plain lane: a client that names the proxy as its HTTP proxy (handlePlain sends on roundTripUpstream).
func hxlPlain(t *testing.T) *hxlRig {
	up := newHXLUp(t, false)
	d := &hxsDialer{addr: up.addr()}
	p, cp := hxsProxy(t, d.dial)
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	pu, _ := url.Parse(srv.URL)
	// Keep-alives stay on: a client that sends "Connection: close" has the proxy close the upstream connection too,
	// and the warm one would never be left idle.
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 30 * time.Second}
	return hxlFinish(t, &hxlRig{name: "plain", p: p, cp: cp, up: up, host: hrHost, log: hxlWatch(p), post: hxPath, get: hxPath, warm: hxlWarm,
		conns: func() int { return int(d.n.Load()) },
		send: func(ctx context.Context, r hxlReq) hxlRes {
			req, err := hxlClientReq(ctx, r, "http://"+hrHost+r.path)
			if err != nil {
				return hxlRes{err: err}
			}
			return hxlRead(client.Do(req))
		}})
}

// hxlMITMProxy is a proxy that terminates TLS for hrHost, dialing through dial, and the function that sends r
// through a CONNECT tunnel to it (serveAdmittedMITMRequest forwards on roundTripUpstream).
func hxlMITMProxy(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (*Proxy, *hcCP, *hxlLog, func(context.Context, hxlReq) hxlRes) {
	t.Helper()
	certPEM, keyPEM := genTestCA(t)
	ca, err := newCertAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	p, cp := hxlNewProxy(t, Options{
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: hxRules(types.HostRuleApproveEach)}),
		Dial:   dial, TLSClientConfig: testInsecureTLSConfig, CA: ca, MITMHosts: []string{hrHost},
	})
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return p, cp, hxlWatch(p), func(ctx context.Context, r hxlReq) hxlRes {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			return hxlRes{err: err}
		}
		defer func() { _ = conn.Close() }()
		defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		if _, err := io.WriteString(conn, "CONNECT "+hrHost+":443 HTTP/1.1\r\nHost: "+hrHost+":443\r\n\r\n"); err != nil {
			return hxlRes{err: err}
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			return hxlRes{err: fmt.Errorf("CONNECT answered %v: %v", resp, err)}
		}
		tc := tls.Client(conn, &tls.Config{ServerName: hrHost, RootCAs: pool})
		if err := tc.HandshakeContext(ctx); err != nil {
			return hxlRes{err: err}
		}
		req, err := hxlClientReq(ctx, r, "https://"+hrHost+r.path)
		if err != nil {
			return hxlRes{err: err}
		}
		if err := req.Write(tc); err != nil {
			return hxlRes{err: err}
		}
		return hxlRead(http.ReadResponse(bufio.NewReader(tc), req))
	}
}

func hxlMITM(t *testing.T) *hxlRig {
	up := newHXLUp(t, true)
	d := &hxsDialer{addr: up.addr()}
	p, cp, log, send := hxlMITMProxy(t, d.dial)
	return hxlFinish(t, &hxlRig{name: "mitm", p: p, cp: cp, up: up, host: hrHost, log: log, post: hxPath, get: hxPath, warm: hxlWarm,
		conns: func() int { return int(d.n.Load()) }, send: send})
}

// hxlKube is the kubectl API door: it sends on its own transport (sendAPIDoor), and an exact request on exactRT,
// the copy of it that trusts the cluster CA alone.
func hxlKube(t *testing.T) *hxlRig {
	up := newHXLUp(t, true)
	d := &hxsDialer{addr: up.addr()}
	mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(types.ResolvedInjection{
			Header: "Authorization", Value: kubeToken, JTI: "kube-jti", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		})
	}))
	t.Cleanup(mint.Close)
	inj := &injector{
		byHost: map[string]*injEntry{kubeHost: {
			grantID: uuid.New(), header: injectedHeader{name: "Authorization", value: "Bearer stale"},
			expiresAt: time.Now().Add(-time.Hour).UnixMilli(), requireTLS: true, rule: egress.InjectionRule{RequireTLS: true},
		}},
		base: mint.URL, token: newTokenSource("RUNTOK"), client: mint.Client(),
	}
	rules := []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: kubeHost, Paths: []string{hxlKubeHold}, Effect: types.HostRuleApproveEach},
		{Host: kubeHost, Effect: types.HostRuleAllow},
	}}}
	p, cp := hxlNewProxy(t, Options{
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{kubeHost + ":6443"}, HostRules: rules}),
		Injector: inj, Dial: d.dial, RunToken: newTokenSource("RUNTOK"),
		KubeAPI: &KubeAPIGrant{Host: kubeHost, Port: kubePort, Namespaces: []string{"team-a"}, Write: true, CAPEM: string(up.caPEM)},
	})
	return hxlFinish(t, &hxlRig{name: "kube door", p: p, cp: cp, up: up, host: kubeHost, post: hxlKubeHold, get: hxlKubeHold, warm: hxlKubeWarm,
		conns: func() int { return int(d.n.Load()) },
		send: func(ctx context.Context, r hxlReq) hxlRes {
			req := hxlServerReq(ctx, r, kubeHost+":6443")
			req.Header.Set("Authorization", kubeSentinel)
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, req, kubeHost, kubePort)
			return hxlRecorded(rec)
		}})
}

// hxlBroker is a brokered route: the git_pat broker's send to the forge (forwardBrokeredGit). The forge and the
// control plane's mint share the upstream, and only the forge's connections count.
func hxlBroker(t *testing.T) *hxlRig {
	up := newHXLUp(t, true)
	var forge atomic.Int32
	rules := []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: hxlGitHost, Paths: []string{hxlGitRepo + "/git-upload-pack", hxlGitRepo + "/info/refs"}, Effect: types.HostRuleApproveEach},
		{Host: hxlGitHost, Effect: types.HostRuleAllow},
	}}}
	p, cp := hxlNewProxy(t, Options{
		Policy: CompilePolicy(types.RunPolicySpec{HostRules: rules}),
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasSuffix(addr, ":8080") { // the mint's own connection
				forge.Add(1)
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, up.addr())
		},
		ControlPlaneURL: "https://wardynd.test:8080", RunToken: newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig, ControlTLS: testInsecureTLSConfig,
		PATGrants: map[string]PATGrant{hxlGitHost: {GrantID: uuid.New()}},
	})
	return hxlFinish(t, &hxlRig{name: "brokered route", p: p, cp: cp, up: up, host: hxlGitHost, post: hxlGitPost, get: hxlGitGet, warm: hxlGitWarm,
		conns: func() int { return int(forge.Load()) },
		send: func(ctx context.Context, r hxlReq) hxlRes {
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, hxlServerReq(ctx, r, "127.0.0.1"))
			return hxlRecorded(rec)
		}})
}

// hxlOrg is the in-process client of a via_org engine: its decision posts are taken, and everything else reaches cp.
type hxlOrg struct{ next http.RoundTripper }

func (o hxlOrg) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/v1/internal/decisions" {
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: r}, nil
	}
	return o.next.RoundTrip(r)
}

// hxlEngineOn is a via_org engine for run that dials through d and asks cp, serving hrHost with its exact rule.
func hxlEngineOn(t *testing.T, run uuid.UUID, cp *hcCP, up *hxlUp, d *hxsDialer) *ViaOrgEngine {
	t.Helper()
	cfg := &Config{
		RunID: run, ControlPlaneURL: cp.srv.URL, RunToken: "RUNTOK", DecisionBufferSize: defaultBufferSize,
		Policy:       types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: hxRules(types.HostRuleApproveEach)},
		MITMHosts:    []string{hrHost},
		TrustedCAPEM: string(up.caPEM),
	}
	e, err := NewViaOrgEngine(t.Context(), cfg, ViaOrgEngineOptions{
		Client: &http.Client{Transport: hxlOrg{cp.srv.Client().Transport}}, Dial: d.dial, LookupIP: publicResolver{}.LookupIP,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e
}

func hxlEngineSend(e *ViaOrgEngine) func(context.Context, hxlReq) hxlRes {
	return func(ctx context.Context, r hxlReq) hxlRes {
		rec := httptest.NewRecorder()
		e.ServeInjected(rec, hxlServerReq(ctx, r, hrHost), hrHost)
		return hxlRecorded(rec)
	}
}

// hxlCPOnly is a control plane that no proxy owns: via_org engines ask it through their own clients.
func hxlCPOnly(t *testing.T) *hcCP {
	t.Helper()
	cp := newHCCP(t, new(Proxy))
	cp.newState = types.ApprovalApproved
	t.Cleanup(func() { hcWait(t, "every exact slot given back", func() bool { return len(exactProcessSlots) == 0 }) })
	return cp
}

// hxlEngine is the via_org engine's ServeInjected (ServeInjected), its decisions in the organisation's control plane.
func hxlEngine(t *testing.T) *hxlRig {
	up := newHXLUp(t, true)
	d := &hxsDialer{addr: up.addr()}
	cp := hxlCPOnly(t)
	e := hxlEngineOn(t, uuid.New(), cp, up, d)
	return hxlFinish(t, &hxlRig{name: "via_org engine", p: e.srv.proxy, cp: cp, up: up, host: hrHost, post: hxPath, get: hxPath, warm: hxlWarm,
		conns: func() int { return int(d.n.Load()) }, send: hxlEngineSend(e)})
}

// hxlLanes are the five lanes.
var hxlLanes = []struct {
	name string
	mk   func(*testing.T) *hxlRig
}{{"plain", hxlPlain}, {"mitm", hxlMITM}, {"kube door", hxlKube}, {"brokered route", hxlBroker}, {"via_org engine", hxlEngine}}

// holdOpen makes the control plane leave every raise pending, for as long as a test needs.
func (g *hxlRig) holdOpen() {
	g.cp.mu.Lock()
	g.cp.newState = types.ApprovalPending
	g.cp.mu.Unlock()
	hostCallSecond = time.Second
}

// decideRow settles the i'th row the control plane holds.
func hxlDecideRow(cp *hcCP, i int, s types.ApprovalState) {
	cp.mu.Lock()
	cp.rows[i].state = s
	cp.mu.Unlock()
}

func hxlRowsAre(t *testing.T, cp *hcCP, n int) {
	t.Helper()
	hcWait(t, fmt.Sprintf("%d rows raised", n), func() bool { rows, _, _ := cp.counts(); return rows >= n })
}

// hxlSlotsBack waits for the lane's exact slots and the process's to be given back.
func (g *hxlRig) slotsBack(t *testing.T) {
	t.Helper()
	hxsSlotsBack(t, g.p)
}

// exactCopies is what the upstream received on path, in order; the query is not part of a recorded path.
func (g *hxlRig) copies(path string) []hxlSeen {
	path, _, _ = strings.Cut(path, "?")
	_, rest, ok := strings.Cut(path, "/wardyn/git/"+hxlGitHost)
	if ok {
		path = rest
	}
	var out []hxlSeen
	for _, s := range g.up.received() {
		if s.path == path {
			out = append(out, s)
		}
	}
	return out
}

// wantAnswered fails unless res is the upstream's echo of body as its count'th request.
func hxlWantEcho(t *testing.T, label string, res hxlRes, body []byte, count int) {
	t.Helper()
	if res.err != nil || res.status != http.StatusOK || res.body != hxlEcho(body, count) {
		t.Errorf("%s: status %d, body %q, err %v; want 200 %q", label, res.status, res.body, res.err, hxlEcho(body, count))
	}
}

// hxlWantNotAnswered fails unless the client got an error or a refusal, whatever the lane's status for it.
func hxlWantNotAnswered(t *testing.T, label string, res hxlRes) {
	t.Helper()
	if res.err == nil && res.status < 400 {
		t.Errorf("%s: status %d, body %q; want an error", label, res.status, res.body)
	}
}

// hxlWantRefusedBy fails unless the client was refused with a row from ruleSource: a 403 carrying it. A client that
// wrote its body to a connection the proxy had already answered and closed may get the connection's end instead; that
// is accepted only from a lane with a decision log (log), only as a reset, a broken pipe or an end of stream, and only
// once the log holds a new row of that source, past the rowsBefore it held when the request was sent.
func hxlWantRefusedBy(t *testing.T, label string, res hxlRes, ruleSource string, log *hxlLog, rowsBefore int) {
	t.Helper()
	row := `"rule_source":"` + ruleSource + `"`
	if res.err != nil {
		if log == nil || !hxlIsReset(res.err) {
			t.Errorf("%s: err %v; want a 403 from %s", label, res.err, ruleSource)
			return
		}
		hcWait(t, label+": the refusal's decision row", func() bool { return log.count(row) > rowsBefore })
		return
	}
	if res.status != http.StatusForbidden || !strings.Contains(res.body, row) {
		t.Errorf("%s: status %d, body %q; want 403 from %s", label, res.status, res.body, ruleSource)
	}
}

// raises is how many times the control plane was asked, and how many rows it holds.
func (g *hxlRig) asked() (rows, raises int) {
	rows, raises, _ = g.cp.counts()
	return rows, raises
}

// each runs one case on a fresh rig of every lane.
func hxlEach(t *testing.T, name string, run func(*testing.T, *hxlRig)) {
	t.Run(name, func(t *testing.T) {
		for _, lane := range hxlLanes {
			t.Run(lane.name, func(t *testing.T) { run(t, lane.mk(t)) })
		}
	})
}

// TestHostExactLanes: every lane that can carry an exact request holds it by its exact bytes and sends it once.
func TestHostExactLanes(t *testing.T) {
	hxlEach(t, "substitution", hxlSubstitution)
	hxlEach(t, "chunked to length", hxlChunkedToLength)
	hxlEach(t, "over the cap", hxlOverCap)
	hxlEach(t, "one delivery", hxlOneDelivery)
	hxlEach(t, "bodyless GET on a warmed connection", hxlWarmedGet)
	hxlEach(t, "a deny committed while held", hxlDeniedWhileHeld)
}

// hxlSubstitution: two bodies to one path are two rows, each bound to its own bytes. A yes for the second sends the
// second and nothing else: the first stays held until its own row is decided, and goes out as itself.
func hxlSubstitution(t *testing.T, g *hxlRig) {
	g.holdOpen()
	a, b := hxlJSON(64, "A"), hxlJSON(64, "B")
	ca := g.start(hxlReq{method: http.MethodPost, path: g.post, body: a})
	hxlRowsAre(t, g.cp, 1)
	cb := g.start(hxlReq{method: http.MethodPost, path: g.post, body: b})
	hxlRowsAre(t, g.cp, 2)
	scopes := g.cp.hxScopes()
	if len(scopes) != 2 || scopes[0].Exact == nil || scopes[1].Exact == nil ||
		scopes[0].Exact.BodySHA256 != hxSum(a) || scopes[1].Exact.BodySHA256 != hxSum(b) || scopes[0].CallSHA256 == scopes[1].CallSHA256 {
		t.Fatalf("scopes %+v; want two rows, each bound to its own body", scopes)
	}
	hxlDecideRow(g.cp, 1, types.ApprovalApproved)
	hxlWantEcho(t, "the second body", cb.result(t), b, 1)
	if !ca.stillHeld() || len(g.up.received()) != 1 {
		t.Errorf("the first body is still held: %v, upstream received %d; want held and one", ca.stillHeld(), len(g.up.received()))
	}
	hxlDecideRow(g.cp, 0, types.ApprovalApproved)
	hxlWantEcho(t, "the first body", ca.result(t), a, 2)
	g.slotsBack(t)
	if rows, raises := g.asked(); rows != 2 || raises != 2 {
		t.Errorf("%d rows, %d raises; want 2 and 2", rows, raises)
	}
}

// hxlChunkedToLength: a body sent chunked is bound by its bytes and sent with their length and no Transfer-Encoding.
func hxlChunkedToLength(t *testing.T, g *hxlRig) {
	body := hxlJSON(3000, "c")
	res := g.send(g.ctx, hxlReq{method: http.MethodPost, path: g.post, body: body, chunked: true})
	hxlWantEcho(t, "the chunked body", res, body, 1)
	g.slotsBack(t)
	sent := g.copies(g.post)
	if len(sent) != 1 || !slicesEqual(sent[0].length, []string{"3000"}) || len(sent[0].te) != 0 || sent[0].n != 3000 {
		t.Errorf("upstream saw %+v; want one copy with Content-Length 3000 and no Transfer-Encoding", sent)
	}
	if scopes := g.cp.hxScopes(); len(scopes) != 1 || scopes[0].Exact.BodyBytes != 3000 || scopes[0].Exact.BodySHA256 != hxSum(body) {
		t.Errorf("scopes %+v; want the 3000 bytes bound", scopes)
	}
}

func slicesEqual(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

// hxlTolerated is log when a client may see the connection's end in place of the answer, else nil.
func hxlTolerated(ok bool, log *hxlLog) *hxlLog {
	if ok {
		return log
	}
	return nil
}

// hxlOverCap: a body of 1 MiB is held and sent; one byte more is refused before anyone is asked, and nothing
// reaches the upstream, whether the length is declared or the body is chunked.
func hxlOverCap(t *testing.T, g *hxlRig) {
	at := hxlJSON(types.MaxHostExactBytes, "m")
	hxlWantEcho(t, "a body of exactly the cap", g.send(g.ctx, hxlReq{method: http.MethodPost, path: g.post, body: at, chunked: true}), at, 1)
	g.slotsBack(t)
	over := hxlJSON(types.MaxHostExactBytes+1, "o")
	row := `"rule_source":"` + ruleSourceHostRuleExactRefused + `"`
	for _, chunked := range []bool{false, true} { // each must leave a refusal row of its own
		before := 0
		if g.log != nil {
			before = g.log.count(row)
		}
		res := g.send(g.ctx, hxlReq{method: http.MethodPost, path: g.post, body: over, chunked: chunked})
		hxlWantRefusedBy(t, fmt.Sprintf("a body over the cap, chunked=%v", chunked), res, ruleSourceHostRuleExactRefused, hxlTolerated(!chunked, g.log), before)
		g.slotsBack(t)
	}
	if rows, raises := g.asked(); rows != 1 || raises != 1 || len(g.up.received()) != 1 {
		t.Errorf("%d rows, %d raises, upstream received %d; want only the body at the cap", rows, raises, len(g.up.received()))
	}
}

// hxlOneDelivery: an upstream that reads the whole body and drops the connection gets one copy, the client an error,
// and no second connection is made.
func hxlOneDelivery(t *testing.T, g *hxlRig) {
	g.up.drop.Store(true)
	body := hxlJSON(1024, "d")
	res := g.send(g.ctx, hxlReq{method: http.MethodPost, path: g.post, body: body})
	hxlWantNotAnswered(t, "a delivery the upstream dropped", res)
	g.slotsBack(t)
	if got := g.up.received(); len(got) != 1 || got[0].sha != hxSum(body) || got[0].n != 1024 || g.conns() != 1 {
		t.Errorf("upstream received %+v on %d connection(s); want one copy of the 1 KiB body on one connection", got, g.conns())
	}
	if _, raises := g.asked(); raises != 1 {
		t.Errorf("%d raises, want 1", raises)
	}
}

// hxlWarmedGet: an ordinary GET leaves a connection open, and the exact GET goes out once on a new one, with neither
// Content-Length nor Transfer-Encoding; a second exact GET does not take the first's connection.
func hxlWarmedGet(t *testing.T, g *hxlRig) {
	hxlWantEcho(t, "the warm GET", g.send(g.ctx, hxlReq{method: http.MethodGet, path: g.warm}), nil, 1)
	if g.conns() != 1 {
		t.Fatalf("%d connections after the warm GET, want 1", g.conns())
	}
	hxlWantEcho(t, "the exact GET", g.send(g.ctx, hxlReq{method: http.MethodGet, path: g.get}), nil, 2)
	g.slotsBack(t)
	got := g.up.received()
	if len(got) != 2 || len(got[1].length) != 0 || len(got[1].te) != 0 || got[1].n != 0 || got[1].remote == got[0].remote || g.conns() != 2 {
		t.Errorf("upstream received %+v on %d connections; want one body-less copy on a new connection", got, g.conns())
	}
	if _, raises := g.asked(); raises != 1 {
		t.Errorf("%d raises, want 1", raises)
	}
	// An exact connection is never left for another exact request either.
	hxlWantEcho(t, "the second exact GET", g.send(g.ctx, hxlReq{method: http.MethodGet, path: g.get}), nil, 3)
	g.slotsBack(t)
	if got := g.up.received(); len(got) != 3 || got[2].remote == got[1].remote || g.conns() != 3 {
		t.Errorf("upstream received %+v on %d connections; want the second exact GET on a connection of its own", got, g.conns())
	}
}

// hxlDeniedWhileHeld: P7's exact row. A run's live deny committed while the exact request waits, then a yes: nothing
// is sent, the client is refused and the slots return to 0.
func hxlDeniedWhileHeld(t *testing.T, g *hxlRig) {
	g.holdOpen()
	c := g.start(hxlReq{method: http.MethodPost, path: g.post, body: hxlJSON(64, "p")})
	hxlRowsAre(t, g.cp, 1)
	g.p.policy.live.set([]string{g.host})
	hxlDecideRow(g.cp, 0, types.ApprovalApproved)
	hxlWantRefusedBy(t, "a request whose host was denied while it waited", c.result(t), "policy:denied", nil, 0)
	g.slotsBack(t)
	if got := g.up.received(); len(got) != 0 || g.conns() != 0 {
		t.Errorf("upstream received %+v on %d connection(s); want none", got, g.conns())
	}
}

// TestHostExactLanesHTTP2OnTheMITMLane: Q9's HTTP/2 row through a terminated tunnel. The upstream negotiates h2 and
// resets the stream after the headers, the error net/http retries a replayable request on: one received copy on one
// connection, an error to the client, and the slots back.
func TestHostExactLanesHTTP2OnTheMITMLane(t *testing.T) {
	var copies atomic.Int32
	cfg := &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}, NextProtos: []string{"h2"}}
	d := &hxsDialer{addr: startTLSPeer(t, cfg, hxsH2Reset(&copies))}
	p, cp, _, send := hxlMITMProxy(t, d.dial)
	for _, r := range []hxlReq{{method: http.MethodGet, path: hxPath}, {method: http.MethodPost, path: hxPath, body: hxlJSON(64, "h")}} {
		copies.Store(0)
		d.n.Store(0)
		hxlWantNotAnswered(t, r.method+" on an HTTP/2 upstream that reset the stream", send(t.Context(), r))
		hxsSlotsBack(t, p)
		if copies.Load() != 1 || d.n.Load() != 1 {
			t.Errorf("%s: %d copies on %d connections; want one copy on one connection", r.method, copies.Load(), d.n.Load())
		}
	}
	if _, raises, _ := cp.counts(); raises != 2 {
		t.Errorf("%d raises, want one for each request", raises)
	}
}

// hxlOneOf waits for one of calls to be answered and reports which; the others are left as they are.
func hxlOneOf(t *testing.T, calls ...*hxlCall) (int, hxlRes) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		for i, c := range calls {
			select {
			case r := <-c.done:
				return i, r
			default:
			}
		}
	}
	t.Fatal("no request was answered")
	return -1, hxlRes{}
}

// TestHostExactLanesTwoEngines: two via_org engines over one control plane. The same request through both is two
// rows (the instance is in the key), a yes for one sends that engine's request once and leaves the other held, and
// a retry through the other engine after the first closed asks again and sends nothing until its own row is decided.
func TestHostExactLanesTwoEngines(t *testing.T) {
	up := newHXLUp(t, true)
	d := &hxsDialer{addr: up.addr()}
	cp := hxlCPOnly(t)
	cp.mu.Lock()
	cp.newState = types.ApprovalPending
	cp.mu.Unlock()
	hostCallSecond = time.Second
	run := uuid.New() // both engines serve the one run, as two replicas would
	ea, eb := hxlEngineOn(t, run, cp, up, d), hxlEngineOn(t, run, cp, up, d)
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	req := hxlReq{method: http.MethodPost, path: hxPath, body: hxlJSON(64, "two")}
	sendA, sendB := hxlEngineSend(ea), hxlEngineSend(eb)

	a := hxlStart(t.Context(), &wg, sendA, req)
	hxlRowsAre(t, cp, 1)
	b := hxlStart(t.Context(), &wg, sendB, req)
	hxlRowsAre(t, cp, 2)
	scopes := cp.hxScopes()
	pa, pb := ea.srv.proxy, eb.srv.proxy
	if len(scopes) != 2 || pa.exactInstance == pb.exactInstance || scopes[0].CallSHA256 == scopes[1].CallSHA256 ||
		scopes[0].Exact.BodySHA256 != scopes[1].Exact.BodySHA256 ||
		scopes[0].Exact.Instance != pa.exactInstance || scopes[1].Exact.Instance != pb.exactInstance {
		t.Fatalf("scopes %+v for instances %s and %s; want two rows that differ only by instance", scopes, pa.exactInstance, pb.exactInstance)
	}

	hxlDecideRow(cp, 0, types.ApprovalApproved)
	hxlWantEcho(t, "the approved engine's request", a.result(t), req.body, 1)
	if !b.stillHeld() || len(up.received()) != 1 {
		t.Errorf("the other engine's request is still held: %v; upstream received %d; want held and one", b.stillHeld(), len(up.received()))
	}
	hcWait(t, "the approved engine's slot given back", func() bool { return len(pa.exactSlots) == 0 })
	if len(pb.exactSlots) != 1 {
		t.Errorf("the other engine holds %d exact slots, want its held request's", len(pb.exactSlots))
	}

	if err := ea.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, before, _ := cp.counts()
	retry := hxlStart(t.Context(), &wg, sendB, req)
	hcWait(t, "the retry's raise", func() bool { _, raises, _ := cp.counts(); return raises > before })
	cp.mu.Lock()
	post, rowB := cp.bodies[before], cp.rows[1].id
	cp.mu.Unlock()
	var raised struct {
		RequestedScope types.HostCallScope `json:"requested_scope"`
		RejoinID       *uuid.UUID          `json:"rejoin_id"`
	}
	if err := json.Unmarshal(post, &raised); err != nil {
		t.Fatalf("the retry's raise %s: %v", post, err)
	}
	if raised.RequestedScope.Exact == nil || raised.RequestedScope.Exact.Instance != pb.exactInstance ||
		raised.RequestedScope.CallSHA256 != scopes[1].CallSHA256 || raised.RejoinID == nil || *raised.RejoinID != rowB {
		t.Errorf("the retry's raise was %s; want engine B's instance and key, rejoining B's pending row %s", post, rowB)
	}
	if rows, _, _ := cp.counts(); rows != 2 || len(up.received()) != 1 {
		t.Errorf("%d rows, upstream received %d; want B's pending row rejoined (2 rows) and one copy", rows, len(up.received()))
	}

	// One yes is spent by one of B's two waiters. The other asks again, on a pending row of its own.
	hxlDecideRow(cp, 1, types.ApprovalApproved)
	i, res := hxlOneOf(t, b, retry)
	hxlWantEcho(t, "the other engine's request", res, req.body, 2)
	other := []*hxlCall{b, retry}[1-i]
	hxlRowsAre(t, cp, 3)
	scopes = cp.hxScopes()
	cp.mu.Lock()
	third := cp.rows[2].state
	cp.mu.Unlock()
	if scopes[2].Exact.Instance != pb.exactInstance || scopes[2].CallSHA256 != scopes[1].CallSHA256 || third != types.ApprovalPending || len(up.received()) != 2 {
		t.Errorf("third row %+v is %s, upstream received %d; want B's key, pending, and two copies", scopes[2], third, len(up.received()))
	}
	hxlDecideRow(cp, 2, types.ApprovalDenied)
	hxlWantRefusedBy(t, "the waiter that lost the yes", other.result(t), ruleSourceHostRuleApprovalDenied, nil, 0)
	hcWait(t, "engine B's slots given back", func() bool { return len(pb.exactSlots) == 0 })
	if got := up.received(); len(got) != 2 {
		t.Errorf("upstream received %d copies, want 2: one for each engine's yes", len(got))
	}
}
