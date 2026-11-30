// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/http2"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// hxsDialer connects every dial to addr and counts the connections.
type hxsDialer struct {
	addr string
	n    atomic.Int32
}

func (d *hxsDialer) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	d.n.Add(1)
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, d.addr)
}

// hxsProxy is a proxy whose rules decide hxPath on hrHost by its exact bytes, dialing through dial, with a control
// plane that approves every raise. Its cleanup waits for every exact slot of the process to be given back.
func hxsProxy(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (*Proxy, *hcCP) {
	t.Helper()
	p := newProxy(Options{
		RunID:  uuid.New(),
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: hxRules(types.HostRuleApproveEach)}),
		Sink:   &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)}, Resolver: publicResolver{},
		Dial: dial, TLSClientConfig: testInsecureTLSConfig,
	})
	cp := newHCCP(t, p)
	cp.newState = types.ApprovalApproved
	t.Cleanup(func() {
		p.transport.CloseIdleConnections()
		hcWait(t, "every exact slot given back", func() bool { return len(exactProcessSlots) == 0 })
	})
	return p, cp
}

// hxsReq is a request to target whose context carries the vetted dial target the lanes set.
func hxsReq(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()
	vetted := "93.184.216.34:80"
	if strings.HasPrefix(target, "https:") {
		vetted = "93.184.216.34:443"
	}
	return hxReq(t, context.WithValue(t.Context(), vettedIPKey{}, vetted), method, target, body)
}

// hxsSlotsBack waits until p's exact slots and the process's are all given back.
func hxsSlotsBack(t *testing.T, p *Proxy) {
	t.Helper()
	hcWait(t, "the exact slots given back", func() bool { return len(p.exactSlots) == 0 && len(exactProcessSlots) == 0 })
}

// hxsSeen is one request an hxsUpstream received, as it arrived.
type hxsSeen struct {
	path, remote string
	length       []string // the Content-Length lines
	te           []string
	body         int
}

// hxsUpstream is an HTTP/1.1 upstream that records each request and counts its connections.
type hxsUpstream struct {
	srv   *httptest.Server
	conns atomic.Int32
	mu    sync.Mutex
	seen  []hxsSeen
}

func newHXSUpstream(t *testing.T) *hxsUpstream {
	t.Helper()
	u := &hxsUpstream{}
	u.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.seen = append(u.seen, hxsSeen{r.URL.Path, r.RemoteAddr, r.Header.Values("Content-Length"), r.TransferEncoding, len(b)})
		u.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	u.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			u.conns.Add(1)
		}
	}
	u.srv.Start()
	t.Cleanup(u.srv.Close)
	return u
}

func (u *hxsUpstream) requests() []hxsSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]hxsSeen(nil), u.seen...)
}

// hxsRoundTrip sends req on roundTripUpstream and reads the whole answer.
func hxsRoundTrip(t *testing.T, p *Proxy, req *http.Request) error {
	t.Helper()
	resp, err := p.roundTripUpstream(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// hxsListen serves each connection to a raw listener with serve, closing it afterwards.
func hxsListen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				serve(c)
			}()
		}
	}()
	return ln.Addr().String()
}

// hxsMismatch is err's HTTP/2 mismatch, or a failure.
func hxsMismatch(t *testing.T, err error) *h2MismatchError {
	t.Helper()
	var mm *h2MismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("err = %v, want an HTTP/2 mismatch", err)
	}
	return mm
}

// TestHostExactSendBodylessGetOnANewConnection: Q9's first row. The shared transport holds an idle connection to
// the upstream, and the exact GET goes out once on a connection of its own, with neither Content-Length nor
// Transfer-Encoding; the shared connection stays for the next ordinary request.
func TestHostExactSendBodylessGetOnANewConnection(t *testing.T) {
	up := newHXSUpstream(t)
	d := &hxsDialer{addr: up.srv.Listener.Addr().String()}
	p, cp := hxsProxy(t, d.dial)
	if err := hxsRoundTrip(t, p, hxsReq(t, http.MethodGet, "http://"+hrHost+"/warm", nil)); err != nil {
		t.Fatal(err)
	}
	if err := hxsRoundTrip(t, p, hxsReq(t, http.MethodGet, "http://"+hrHost+hxPath, nil)); err != nil {
		t.Fatal(err)
	}
	hxsSlotsBack(t, p)
	var reused bool
	next := hxsReq(t, http.MethodGet, "http://"+hrHost+"/warm", nil)
	next = next.WithContext(httptrace.WithClientTrace(next.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
	}))
	if err := hxsRoundTrip(t, p, next); err != nil {
		t.Fatal(err)
	}
	seen := up.requests()
	if len(seen) != 3 || seen[1].path != hxPath {
		t.Fatalf("upstream saw %+v, want warm, the exact GET, warm", seen)
	}
	if e := seen[1]; len(e.length) != 0 || e.te != nil || e.body != 0 {
		t.Errorf("exact GET arrived with Content-Length %v, Transfer-Encoding %v, %d body bytes; want none", e.length, e.te, e.body)
	}
	if seen[1].remote == seen[0].remote || up.conns.Load() != 2 {
		t.Errorf("exact GET on %s after the warm one on %s, %d connections; want its own connection", seen[1].remote, seen[0].remote, up.conns.Load())
	}
	if !reused || seen[2].remote != seen[0].remote {
		t.Errorf("the next ordinary request reused=%v on %s; want the shared idle connection %s", reused, seen[2].remote, seen[0].remote)
	}
	if _, raises, _ := cp.counts(); raises != 1 {
		t.Errorf("raises %d, want the exact GET's one", raises)
	}
}

// TestHostExactSendEmptyPostIsOneChunkedEmptyRequest: Q9's second row, a 0-byte exact POST. Its body is never nil
// or http.NoBody, so net/http cannot replay it, and it sends that body chunked: one request with an empty body. An
// upstream that insists on a Content-Length may refuse it; that fails closed and is never a second copy.
func TestHostExactSendEmptyPostIsOneChunkedEmptyRequest(t *testing.T) {
	up := newHXSUpstream(t)
	d := &hxsDialer{addr: up.srv.Listener.Addr().String()}
	p, _ := hxsProxy(t, d.dial)
	if err := hxsRoundTrip(t, p, hxsReq(t, http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader(""))); err != nil {
		t.Fatal(err)
	}
	hxsSlotsBack(t, p)
	seen := up.requests()
	if len(seen) != 1 {
		t.Fatalf("upstream saw %+v, want one request", seen)
	}
	if e := seen[0]; len(e.length) != 0 || len(e.te) != 1 || e.te[0] != "chunked" || e.body != 0 {
		t.Errorf("0-byte POST arrived with Content-Length %v, Transfer-Encoding %v, %d body bytes; want chunked and empty", e.length, e.te, e.body)
	}
}

// TestHostExactSendWireFraming: a chunked exact POST as the upstream receives it. A non-empty body goes out with its
// Content-Length and no Transfer-Encoding; an empty one goes out chunked and empty, since its body is never nil and
// net/http does not know it is empty.
func TestHostExactSendWireFraming(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		length []string
		te     []string
	}{
		{"0 bytes", "", nil, []string{"chunked"}},
		{"17 bytes", `{"items":[1,2,3]}`, []string{"17"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newHXSUpstream(t)
			d := &hxsDialer{addr: up.srv.Listener.Addr().String()}
			p, _ := hxsProxy(t, d.dial)
			req := hxsReq(t, http.MethodPost, "http://"+hrHost+hxPath, io.MultiReader(strings.NewReader(tc.body)))
			req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
			if err := hxsRoundTrip(t, p, req); err != nil {
				t.Fatal(err)
			}
			hxsSlotsBack(t, p)
			seen := up.requests()
			if len(seen) != 1 {
				t.Fatalf("upstream saw %+v, want one request", seen)
			}
			if e := seen[0]; !slices.Equal(e.length, tc.length) || !slices.Equal(e.te, tc.te) || e.body != len(tc.body) {
				t.Errorf("arrived with Content-Length %v, Transfer-Encoding %v, %d body bytes; want %v, %v, %d",
					e.length, e.te, e.body, tc.length, tc.te, len(tc.body))
			}
		})
	}
}

// TestHostExactSendDroppedAfterTheBody: Q9's third row. The upstream reads the whole 1 KiB body, then drops the
// connection without answering: one received copy, an error, no second connection.
func TestHostExactSendDroppedAfterTheBody(t *testing.T) {
	var copies atomic.Int32
	d := &hxsDialer{addr: hxsListen(t, func(c net.Conn) {
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		if n, _ := io.Copy(io.Discard, req.Body); n == 1024 {
			copies.Add(1)
		}
	})}
	p, _ := hxsProxy(t, d.dial)
	err := hxsRoundTrip(t, p, hxsReq(t, http.MethodPost, "http://"+hrHost+hxPath, bytes.NewReader(bytes.Repeat([]byte("b"), 1024))))
	if err == nil {
		t.Fatal("a dropped connection answered the exact POST")
	}
	hxsSlotsBack(t, p)
	hcWait(t, "the upstream's copy", func() bool { return copies.Load() >= 1 })
	if copies.Load() != 1 || d.n.Load() != 1 {
		t.Errorf("copies %d on %d connections; want one copy on one connection", copies.Load(), d.n.Load())
	}
}

// hxsH2Reset is an HTTP/2 peer that refuses every stream right after its headers, counting them.
func hxsH2Reset(copies *atomic.Int32) func(*tls.Conn) {
	return func(tc *tls.Conn) {
		br := bufio.NewReader(tc)
		pre := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(br, pre); err != nil || string(pre) != http2.ClientPreface {
			return
		}
		fr := http2.NewFramer(tc, br)
		if fr.WriteSettings() != nil {
			return
		}
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				return
			}
			switch f := f.(type) {
			case *http2.SettingsFrame:
				if !f.IsAck() {
					_ = fr.WriteSettingsAck()
				}
			case *http2.HeadersFrame:
				copies.Add(1)
				_ = fr.WriteRSTStream(f.StreamID, http2.ErrCodeRefusedStream)
			}
		}
	}
}

// TestHostExactSendHTTP2StreamReset: Q9's fourth row. The upstream negotiates h2 by ALPN and refuses the stream
// after its headers, the error net/http retries a replayable request on: one received copy, an error.
func TestHostExactSendHTTP2StreamReset(t *testing.T) {
	var copies atomic.Int32
	cfg := &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}, NextProtos: []string{"h2"}}
	d := &hxsDialer{addr: startTLSPeer(t, cfg, hxsH2Reset(&copies))}
	p, _ := hxsProxy(t, d.dial)
	if err := hxsRoundTrip(t, p, hxsReq(t, http.MethodGet, "https://"+hrHost+hxPath, nil)); err == nil {
		t.Fatal("a refused stream answered the exact GET")
	}
	hxsSlotsBack(t, p)
	if copies.Load() != 1 || d.n.Load() != 1 {
		t.Errorf("copies %d on %d connections; want one copy on one connection", copies.Load(), d.n.Load())
	}
}

// TestHostExactSendHTTP2Unasked: Q9's fifth and sixth rows. A peer that speaks HTTP/2 unasked is refused as a
// mismatch and never resent. Sniffed before a write, it receives no application byte on the one connection; answering
// after the request head, it received one copy. Each peer reports when its connection closes. Either way the host is
// remembered, and a later exact request to it is refused unasked, with no dial and no raise.
func TestHostExactSendHTTP2Unasked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*tls.Conn) int64 // what the connection received, reported once it closes
		want  int64
	}{
		{"sniffed before a write: application bytes", func(c *tls.Conn) int64 {
			if http2.NewFramer(c, nil).WriteSettings() != nil {
				return -1
			}
			n, _ := io.Copy(io.Discard, c)
			return n
		}, 0},
		{"a preface after the request head: copies", func(c *tls.Conn) int64 {
			br := bufio.NewReader(c)
			if !awaitRequest(br) {
				return 0
			}
			if _, err := c.Write([]byte(fieldReportFrames)); err == nil {
				drain(c, br)
			}
			return 1
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan int64, 4)
			d := &hxsDialer{addr: startTLSPeer(t, noALPNConfig(t), func(c *tls.Conn) { got <- tc.serve(c) })}
			p, cp := hxsProxy(t, d.dial)
			err := hxsRoundTrip(t, p, hxsReq(t, http.MethodGet, "https://"+hrHost+hxPath, nil))
			if mm := hxsMismatch(t, err); !mm.notResent || mm.h2Err != nil {
				t.Errorf("mismatch notResent=%v h2Err=%v; want not resent", mm.notResent, mm.h2Err)
			}
			hxsSlotsBack(t, p)
			select {
			case n := <-got:
				if n != tc.want {
					t.Errorf("the connection received %d, want %d", n, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the peer's connection did not close")
			}
			err = hxsRoundTrip(t, p, hxsReq(t, http.MethodGet, "https://"+hrHost+hxPath, nil))
			if _, raises, _ := cp.counts(); hxRefusedBy(err) != ruleSourceHostRuleExactRefused || raises != 1 || d.n.Load() != 1 || len(got) != 0 {
				t.Errorf("the next exact request: %v, %d raises, %d dials, %d more connections; want refused unasked", err, raises, d.n.Load(), len(got))
			}
		})
	}
}

// hxsGatedConn passes the first request head through and holds every later write until open is closed.
type hxsGatedConn struct {
	net.Conn
	open     <-chan struct{}
	head     []byte
	headDone bool
}

func (c *hxsGatedConn) Write(b []byte) (int, error) {
	if c.headDone {
		<-c.open
		return c.Conn.Write(b)
	}
	c.head = append(c.head, b...)
	i := bytes.Index(c.head, []byte("\r\n\r\n"))
	if i < 0 {
		return c.Conn.Write(b)
	}
	c.headDone = true
	cut := len(b) - (len(c.head) - i - 4)
	n, err := c.Conn.Write(b[:cut])
	if err != nil || cut == len(b) {
		return n, err
	}
	<-c.open
	m, err := c.Conn.Write(b[cut:])
	return n + m, err
}

// TestHostExactSendStreamsWhileTheSlotIsHeld: through roundTripUpstream, the upstream answers before it reads the
// body. The response streams while the slot is held; once the upstream has the whole body the slots are back while
// the response still streams, and the request keeps no payload and is not admitted again.
func TestHostExactSendStreamsWhileTheSlotIsHeld(t *testing.T) {
	uploaded, hold := make(chan int64, 1), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		n, _ := io.Copy(io.Discard, r.Body)
		uploaded <- n
		_, _ = io.WriteString(w, "second")
		w.(http.Flusher).Flush()
		<-hold
	}))
	defer up.Close()
	defer close(hold)
	open := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(open) }) })
	p, _ := hxsProxy(t, func(ctx context.Context, network, _ string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return &hxsGatedConn{Conn: c, open: open}, nil
	})
	payload := bytes.Repeat([]byte("x"), 64<<10)
	resp, err := p.roundTripUpstream(hxsReq(t, http.MethodPost, "http://"+hrHost+hxPath, bytes.NewReader(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got := make([]byte, 5); func() bool { _, err := io.ReadFull(resp.Body, got); return err != nil || string(got) != "first" }() {
		t.Fatal("the response's first bytes did not arrive")
	}
	if len(p.exactSlots) != 1 || len(exactProcessSlots) != 1 || len(uploaded) != 0 {
		t.Fatalf("slots %d/%d, upload done %v while the body is held back; want both slots held", len(p.exactSlots), len(exactProcessSlots), len(uploaded) != 0)
	}
	once.Do(func() { close(open) })
	if n := <-uploaded; n != int64(len(payload)) {
		t.Fatalf("upstream read %d bytes, want %d", n, len(payload))
	}
	if got := make([]byte, 6); func() bool { _, err := io.ReadFull(resp.Body, got); return err != nil || string(got) != "second" }() {
		t.Fatal("the response's later bytes did not arrive")
	}
	hcWait(t, "the slots back while the response streams", func() bool { return len(p.exactSlots) == 0 && len(exactProcessSlots) == 0 })
	b, ok := resp.Request.Body.(*exactBody)
	if !ok || !hxDetached(b) {
		t.Fatalf("the sent request's body is %T, detached %v; want the released exact body", resp.Request.Body, ok && hxDetached(b))
	}
	if _, err := p.outboundHostRuleRefused(resp.Request); hxRefusedBy(err) != ruleSourceHostRuleExactRefused {
		t.Errorf("a released reader was admitted again: %v", err)
	}
}

// hxsCountRT counts its round trips and passes each to next, or, with no next, reads the body and answers 200.
type hxsCountRT struct {
	n    atomic.Int32
	next http.RoundTripper
}

func (c *hxsCountRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	if c.next != nil {
		return c.next.RoundTrip(r)
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
}

// TestHostExactSendDoorTransports: sendAPIDoor's value table. A door with no transport of its own sends on
// roundTripUpstream; with one, an ordinary request goes on rt and an exact one on exactRT, or is refused with
// errExactNoTransport and its slot given back when the door has no exactRT.
func TestHostExactSendDoorTransports(t *testing.T) {
	for _, tc := range []struct {
		name            string
		rt, exactRT     bool
		path            string
		upstream, viaRT int
		viaExact        int
		noTransport     bool
	}{
		{"no rt, ordinary", false, false, "/other", 1, 0, 0, false},
		{"no rt, exact", false, false, hxPath, 1, 0, 0, false},
		{"no rt, exactRT set, exact", false, true, hxPath, 1, 0, 0, false},
		{"rt, ordinary", true, false, "/other", 0, 1, 0, false},
		{"rt and exactRT, ordinary", true, true, "/other", 0, 1, 0, false},
		{"rt and exactRT, exact", true, true, hxPath, 0, 0, 1, false},
		{"rt, no exactRT, exact", true, false, hxPath, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newHXSUpstream(t)
			d := &hxsDialer{addr: up.srv.Listener.Addr().String()}
			p, _ := hxsProxy(t, d.dial)
			rt, exact := &hxsCountRT{}, &hxsCountRT{}
			var door apiDoor
			if tc.rt {
				door.rt = rt
			}
			if tc.exactRT {
				door.exactRT = exact
			}
			resp, err := p.sendAPIDoor(door, hxsReq(t, http.MethodPost, "http://"+hrHost+tc.path, strings.NewReader("abc")))
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if tc.noTransport != errors.Is(err, errExactNoTransport) || (!tc.noTransport && err != nil) {
				t.Fatalf("err %v, want errExactNoTransport %v", err, tc.noTransport)
			}
			hxsSlotsBack(t, p)
			if got := []int{len(up.requests()), int(rt.n.Load()), int(exact.n.Load())}; got[0] != tc.upstream || got[1] != tc.viaRT || got[2] != tc.viaExact {
				t.Errorf("upstream, rt, exactRT = %v, want [%d %d %d]", got, tc.upstream, tc.viaRT, tc.viaExact)
			}
		})
	}
}

// TestHostExactSendKubeDoor: Q9's kubectl row. An exact write through the door goes out once on exactRT, the
// copy of the door's transport that trusts the cluster CA alone; the same server is refused on the egress roots.
func TestHostExactSendKubeDoor(t *testing.T) {
	const path = "/api/v1/namespaces/team-a/configmaps"
	body := `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"a"}}`
	hold := func(h *kubeHarness) *hcCP {
		h.p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: kubeHost, Methods: []string{http.MethodPost}, Paths: []string{path}, Effect: types.HostRuleApproveEach},
			{Host: kubeHost, Effect: types.HostRuleAllow},
		}}}
		cp := newHCCP(t, h.p)
		cp.newState = types.ApprovalApproved
		return cp
	}
	t.Run("the cluster CA", func(t *testing.T) {
		h := newKubeHarness(t, kubeOpts{write: true, caPEM: true})
		cp := hold(h)
		rt, exact := &hxsCountRT{next: h.p.kube.rt}, &hxsCountRT{next: h.p.kube.exactRT}
		h.p.kube.rt, h.p.kube.exactRT = rt, exact
		rec := h.tunnelBody(t, http.MethodPost, path, body, "Content-Type: application/json")
		hxsSlotsBack(t, h.p)
		if rec.Code != http.StatusOK || exact.n.Load() != 1 || rt.n.Load() != 0 {
			t.Fatalf("status %d (%s), exactRT %d, rt %d; want 200 sent once on exactRT", rec.Code, rec.Body.String(), exact.n.Load(), rt.n.Load())
		}
		h.mu.Lock()
		got := append([]string(nil), h.bodies...)
		h.mu.Unlock()
		if _, raises, _ := cp.counts(); len(got) != 1 || got[0] != body || raises != 1 {
			t.Errorf("API server got %q after %d raises; want the approved body once", got, raises)
		}
	})
	t.Run("the egress roots", func(t *testing.T) {
		h := newKubeHarness(t, kubeOpts{write: true})
		cp := hold(h)
		rec := h.tunnelBody(t, http.MethodPost, path, body, "Content-Type: application/json")
		hxsSlotsBack(t, h.p)
		if _, raises, _ := cp.counts(); rec.Code < 400 || len(h.upstreamSaw()) != 0 || raises != 1 {
			t.Errorf("status %d, API server saw %q after %d raises; want refused on the egress roots", rec.Code, h.upstreamSaw(), raises)
		}
	})
}
