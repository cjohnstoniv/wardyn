// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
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

// The HTTP/2 memo holds at most h2MemoMax peers: past it the memo starts empty again.
func TestH2MemoIsBounded(t *testing.T) {
	var m h2Memo
	for i := range h2MemoMax + 10 {
		m.Store("host"+strconv.Itoa(i)+".test:443", i%2 == 0)
	}
	held := 0
	for i := range h2MemoMax + 10 {
		if _, ok := m.Load("host" + strconv.Itoa(i) + ".test:443"); ok {
			held++
		}
	}
	if held == 0 || held > h2MemoMax {
		t.Fatalf("memo holds %d peers, want between 1 and %d", held, h2MemoMax)
	}
	if v, ok := m.Load("host" + strconv.Itoa(h2MemoMax+9) + ".test:443"); !ok || v.(bool) != ((h2MemoMax+9)%2 == 0) {
		t.Fatalf("the newest peer = (%v, %v), want it held with its own verdict", v, ok)
	}
}

// A request already written to a peer that answers HTTP/2 is resent only when repeating it is safe; one that never
// reached the peer's request path (a sniffed peer) may always go again.
func TestResendableNeedsAReplayGuaranteeAfterAWrite(t *testing.T) {
	t.Parallel()
	req := func(method, key string, rebuild bool) (*http.Request, *shieldedBody) {
		r, err := http.NewRequest(method, "https://example.test/v1", bytes.NewReader([]byte("payload")))
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			r.Header.Set(key, "k1")
		}
		if !rebuild {
			r.GetBody = nil
		}
		return r, &shieldedBody{rc: io.NopCloser(bytes.NewReader([]byte("payload")))}
	}
	for _, tc := range []struct {
		name    string
		method  string
		key     string
		sniffed bool
		want    bool
	}{
		{"POST answered", http.MethodPost, "", false, false},
		{"PUT answered", http.MethodPut, "", false, false},
		{"POST answered with an idempotency key", http.MethodPost, "Idempotency-Key", false, true},
		{"GET answered", http.MethodGet, "", false, true},
		{"POST on a sniffed peer", http.MethodPost, "", true, true},
	} {
		r, shield := req(tc.method, tc.key, true)
		if _, ok := resendable(r, shield, tc.sniffed); ok != tc.want {
			t.Errorf("%s: resendable = %v, want %v", tc.name, ok, tc.want)
		}
	}
	empty, err := http.NewRequest(http.MethodPost, "https://example.test/v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resendable(empty, nil, false); ok {
		t.Error("a POST with no body, answered, must not be resent")
	}
}

// The peer answers HTTP/2 only after it read the request, so the first send's outcome is unknown: a POST is sent once
// (one tunnel), a GET goes again over HTTP/2 (a second one).
func TestH2MismatchResendsOnlyWhatIsSafeToRepeat(t *testing.T) {
	for _, tc := range []struct {
		method    string
		wantCode  int
		minTunnel int32
		maxTunnel int32
	}{{http.MethodPost, http.StatusBadRequest, 1, 1}, {http.MethodGet, http.StatusBadRequest, 2, 4}} {
		peer := startH2Peer(t)
		p, _ := newH2TestProxy(t, peer, awsHost)
		rec := httptest.NewRecorder()
		p.serveMITMRequest(rec, httptest.NewRequest(tc.method, "https://"+awsHost+"/", nil), awsHost, 443)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: status = %d, want %d (body %q)", tc.method, rec.Code, tc.wantCode, rec.Body.String())
		}
		if got := peer.connects.Load(); got < tc.minTunnel || got > tc.maxTunnel {
			t.Errorf("%s: peer connections = %d, want %d to %d", tc.method, got, tc.minTunnel, tc.maxTunnel)
		}
		if tc.method == http.MethodPost && !strings.Contains(rec.Body.String(), "cannot be replayed") {
			t.Errorf("POST: body %q, want the reason the resend was skipped", rec.Body.String())
		}
	}
}

// closeCountBody is a request body that counts its Close calls.
type closeCountBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *closeCountBody) Close() error { b.closes.Add(1); return nil }

// Every request body the egress round trip is given is closed exactly once, whatever the attempt came to.
func TestRoundTripUpstreamClosesTheBodyOnce(t *testing.T) {
	ctx := context.WithValue(t.Context(), vettedIPKey{}, "93.184.216.34:443")
	run := func(t *testing.T, p *Proxy, rebuild bool) {
		t.Helper()
		body := &closeCountBody{Reader: strings.NewReader("payload")}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://h2.test/", body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len("payload"))
		req.GetBody = nil
		if rebuild {
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("payload")), nil }
		}
		if resp, err := p.roundTripUpstream(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		hcWait(t, "the body closed", func() bool { return body.closes.Load() >= 1 })
		time.Sleep(50 * time.Millisecond)
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("body closed %d times, want 1", got)
		}
	}
	t.Run("answered", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }))
		defer srv.Close()
		p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, testInsecureTLSConfig)
		run(t, p, false)
	})
	t.Run("dial fails", func(t *testing.T) {
		p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", "127.0.0.1:1", nil, testInsecureTLSConfig)
		run(t, p, false)
	})
	t.Run("answered with a head too long to check", func(t *testing.T) {
		pad := "X-Pad: " + strings.Repeat("a", defaultHeadCaptureLimit)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeHopAnswers(t, w, r, []string{hopAnswer("HTTP/1.1 202 Accepted", "Connection: close, X-Hop", pad)})
		}))
		defer srv.Close()
		p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, testInsecureTLSConfig)
		run(t, p, false)
	})
	for name, rebuild := range map[string]bool{"sniffed, body reused over HTTP/2": false, "sniffed, body rebuilt for HTTP/2": true} {
		t.Run(name, func(t *testing.T) {
			var c h2Counts
			p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK",
				startTLSPeer(t, noALPNConfig(t), serveH2Unasked(&c)), nil, testInsecureTLSConfig)
			run(t, p, rebuild)
			if c.h2.Load() != 1 {
				t.Fatalf("peer served %d HTTP/2 requests, want the resend", c.h2.Load())
			}
		})
	}
}

// A resend refused by egress.tls.post_quantum is that policy's 403 and one decision, not a protocol mismatch.
func TestPQRequire_RefusalOnTheHTTP2ResendIsThePolicy(t *testing.T) {
	var firstDial atomic.Bool
	mismatch := startH2MismatchPeer(t)
	classical := noALPNConfig(t)
	classical.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256}
	classicalAddr := startTLSPeer(t, classical, func(*tls.Conn) {})
	p := newProxy(Options{
		RunID:    uuid.New(),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"h2.test"}}),
		Sink:     &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 64)},
		Resolver: publicResolver{},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			addr := classicalAddr
			if firstDial.CompareAndSwap(false, true) {
				addr = mismatch // the HTTP/1.1 attempt: a hybrid origin that answers HTTP/2
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		},
		TLSClientConfig:    testInsecureTLSConfig,
		ControlTLS:         testInsecureTLSConfig,
		PostQuantumRequire: true,
	})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "https://h2.test/thing"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}
	var pq, other int
	for _, d := range pqRows(p) {
		if d.Decision == egress.Deny && d.RuleSource == ruleSourcePostQuantum && d.OriginTLSGroup == "X25519" {
			pq++
		} else {
			other++
		}
	}
	if pq != 1 || other != 0 {
		t.Fatalf("rows: %d post-quantum denies and %d others, want one and none", pq, other)
	}
}

func TestParseUpstreamProxyUsernameOnlyKeepsTheSeparator(t *testing.T) {
	up, err := parseUpstreamProxy("http://tok@proxy:8080")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("tok:")); up.authHeader != want {
		t.Fatalf("authHeader = %q, want %q", up.authHeader, want)
	}
	var masksUsername bool
	for _, v := range up.maskValues() {
		masksUsername = masksUsername || string(v) == "tok"
	}
	if !masksUsername {
		t.Fatal("maskValues does not hold the username of a username-only credential")
	}
}

// connectHead is a parent proxy's CONNECT answer of about n bytes: a 200 and filler header lines.
func connectHead(n int) string {
	var b strings.Builder
	b.WriteString("HTTP/1.1 200 Connection Established\r\n")
	for b.Len() < n {
		b.WriteString("X-Pad: " + strings.Repeat("a", 900) + "\r\n")
	}
	b.WriteString("\r\n")
	return b.String()
}

// The parent's CONNECT reply head is read through a byte budget: a head inside it opens a usable tunnel (bytes sent
// right behind it included); one past it is an error that closes the connection.
func TestUpstreamCONNECTResponseHeadBudget(t *testing.T) {
	serve := func(head string, closed chan struct{}) string {
		return hxsListen(t, func(c net.Conn) {
			if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
				return
			}
			_, _ = c.Write([]byte(head + "tunnel-bytes"))
			_, _ = io.Copy(io.Discard, c) // returns once the proxy closes its side
			close(closed)
		})
	}
	dial := func(addr string) (net.Conn, error) {
		up, err := parseUpstreamProxy("http://" + addr)
		if err != nil {
			t.Fatal(err)
		}
		return newUpstreamProxy(t, up).dialThroughUpstream(context.Background(), "tls.test", 443)
	}
	t.Run("within the budget", func(t *testing.T) {
		conn, err := dial(serve(connectHead(connectResponseHeadMax/2), make(chan struct{})))
		if err != nil {
			t.Fatalf("dialThroughUpstream: %v", err)
		}
		defer conn.Close()
		got := make([]byte, len("tunnel-bytes"))
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "tunnel-bytes" {
			t.Fatalf("tunnel read = %q, %v; want the bytes behind the head", got, err)
		}
	})
	t.Run("past the budget", func(t *testing.T) {
		closed := make(chan struct{})
		conn, err := dial(serve(connectHead(connectResponseHeadMax*2), closed))
		if err == nil {
			_ = conn.Close()
			t.Fatal("an over-budget head opened a tunnel")
		}
		if !strings.Contains(err.Error(), "head exceeds") {
			t.Errorf("error = %v, want the bounded-head error", err)
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("the parent connection stayed open")
		}
	})
}

// The setup budget covers the CONNECT write and the reply as well as the dial, a cancelled caller ends the
// handshake at once, and a tunnel that came up lives on past the budget.
func TestUpstreamCONNECTSetupBudget(t *testing.T) {
	setup := func(t *testing.T, budget time.Duration) (p *Proxy, parent net.Conn) {
		t.Helper()
		prev := upstreamConnectTimeout
		upstreamConnectTimeout = budget
		t.Cleanup(func() { upstreamConnectTimeout = prev })
		up, err := parseUpstreamProxy("http://127.0.0.1:3128")
		if err != nil {
			t.Fatal(err)
		}
		p = newUpstreamProxy(t, up)
		client, parent := net.Pipe()
		p.dial = func(context.Context, string, string) (net.Conn, error) { return client, nil }
		t.Cleanup(func() { _ = client.Close(); _ = parent.Close() })
		return p, parent
	}
	finishes := func(t *testing.T, ctx context.Context, p *Proxy) <-chan error {
		t.Helper()
		ch := make(chan error, 1)
		go func() {
			c, err := p.dialThroughUpstream(ctx, "tls.test", 443)
			if err == nil {
				_ = c.Close()
			}
			ch <- err
		}()
		return ch
	}
	wantErr := func(t *testing.T, ch <-chan error, within time.Duration) {
		t.Helper()
		select {
		case err := <-ch:
			if err == nil {
				t.Fatal("dialThroughUpstream succeeded, want an error")
			}
		case <-time.After(within):
			t.Fatalf("dialThroughUpstream still waiting after %v", within)
		}
	}
	t.Run("a blocked write ends within the budget", func(t *testing.T) {
		p, _ := setup(t, 50*time.Millisecond) // nothing reads the pipe: the write blocks
		wantErr(t, finishes(t, context.Background(), p), 2*time.Second)
	})
	t.Run("cancellation ends a blocked write", func(t *testing.T) {
		p, _ := setup(t, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		ch := finishes(t, ctx, p)
		time.AfterFunc(50*time.Millisecond, cancel)
		wantErr(t, ch, 2*time.Second)
	})
	t.Run("cancellation ends a silent reply", func(t *testing.T) {
		p, parent := setup(t, time.Minute)
		go func() { _, _ = io.Copy(io.Discard, parent) }()
		ctx, cancel := context.WithCancel(context.Background())
		ch := finishes(t, ctx, p)
		time.AfterFunc(50*time.Millisecond, cancel)
		wantErr(t, ch, 2*time.Second)
	})
	t.Run("a tunnel outlives the setup budget", func(t *testing.T) {
		p, parent := setup(t, time.Second)
		go func() {
			if _, err := http.ReadRequest(bufio.NewReader(parent)); err != nil {
				return
			}
			_, _ = parent.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
			time.Sleep(1200 * time.Millisecond) // past the setup budget
			_, _ = parent.Write([]byte("pong"))
		}()
		conn, err := p.dialThroughUpstream(context.Background(), "tls.test", 443)
		if err != nil {
			t.Fatalf("dialThroughUpstream: %v", err)
		}
		defer conn.Close()
		got := make([]byte, 4)
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "pong" {
			t.Fatalf("tunnel read after the budget = %q, %v; want pong", got, err)
		}
	})
}
