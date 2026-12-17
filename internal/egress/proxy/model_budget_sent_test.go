// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// A model call ends the token budget unanswered only when the transport wrote the whole request to the upstream
// on some attempt (model_usage.go sentSignal). These cases drive that rule on the terminated model route, the
// exact-held send and the Bedrock re-sign door.

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// resetsAfterBody is an upstream that reads the request and drops the connection without an answer.
func resetsAfterBody(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}
}

// staleConn is a connection whose writes fail with nothing written once it has gone stale.
type staleConn struct {
	net.Conn
	stale atomic.Bool
}

func (c *staleConn) Write(b []byte) (int, error) {
	if c.stale.Load() {
		return 0, errors.New("write: broken pipe")
	}
	return c.Conn.Write(b)
}

// staleDialer makes connections that can all be turned stale at once.
type staleDialer struct {
	next  func(ctx context.Context, network, addr string) (net.Conn, error)
	conns []*staleConn
	dials atomic.Int32
}

func (d *staleDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := d.next(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	d.dials.Add(1)
	sc := &staleConn{Conn: c}
	d.conns = append(d.conns, sc)
	return sc, nil
}

func (d *staleDialer) goStale() {
	for _, c := range d.conns {
		c.stale.Store(true)
	}
}

// A request the transport writes nothing of on a stale keep-alive connection and sends again in full on a new one,
// and that the upstream then drops, ends the token budget: the resend carries a fresh body, and the write is what counts.
func TestModelBudgetUnansweredCallAfterAKeepAliveResend(t *testing.T) {
	var d staleDialer
	var g *budgetRig
	drop := resetsAfterBody(t)
	g = newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1_000_000}, func(w http.ResponseWriter, r *http.Request) {
		if g.hits.Load() == 1 { // the rig counted this call before it got here
			_, _ = w.Write([]byte(budgetAnthropic))
			return
		}
		drop(w, r)
	}, func(o *Options) {
		d.next = o.Dial
		o.Dial = d.dial
		o.Scanner = scanEngine(t, "alert", scanTestSecret) // a scanned body is sent from a buffer, which the transport can replay
	})
	// Over the transport's 4 KiB write buffer, so part of the body is read before the first write fails.
	big := `{"model":"claude-x","messages":[],"pad":"` + strings.Repeat("a", 9000) + `"}`
	if rec := g.post(anthropicHost, "/v1/messages", big); rec.Code != http.StatusOK {
		t.Fatalf("the first call: status %d, want 200", rec.Code)
	}
	if done, _ := g.p.budget.exhausted(); done {
		t.Fatal("the answered call ended the budget")
	}
	d.goStale()
	if rec := g.post(anthropicHost, "/v1/messages", big); rec.Code != http.StatusBadGateway {
		t.Fatalf("the resent call: status %d, want 502", rec.Code)
	}
	if n := d.dials.Load(); n != 2 {
		t.Fatalf("dials = %d, want 2: the second call did not reuse a connection and send again", n)
	}
	if done, cause := g.p.budget.exhausted(); !done || cause != budgetUncountedEarlierCause {
		t.Fatalf("exhausted = %v (%q), want an ended budget", done, cause)
	}
}

func exactModelRules(host, path string) []types.HostRuleSet {
	return []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: host, Paths: []string{path}, Effect: types.HostRuleApproveEach},
		{Host: host, Effect: types.HostRuleAllow},
	}}}
}

func wantUntouchedBudget(t *testing.T, g *budgetRig) {
	t.Helper()
	if done, cause := g.p.budget.exhausted(); done || g.p.budget.spent != 0 {
		t.Fatalf("exhausted = %v (%q) spent %d, want an untouched budget", done, cause, g.p.budget.spent)
	}
}

// An exact-held model call reads its body to hold it. One a person declines, one the client walks away from, one
// that waited out the hold window and one whose dial fails after approval were never sent, so none is charged.
func TestModelBudgetExactHeldCallNeverSent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state types.ApprovalState
		abort bool // the client gives up while the call is held, well inside the hold window
		down  bool // the upstream is gone when the approved call dials
		code  int
		said  string // what the refusal's detail header says, when it is the answer to a held call
	}{
		{"declined", types.ApprovalDenied, false, false, http.StatusForbidden, ""},
		{"the client went away", types.ApprovalPending, true, false, http.StatusForbidden, "the client went away"},
		{"the hold timed out", types.ApprovalPending, false, false, http.StatusForbidden, "until a person decides"},
		{"the dial fails after approval", types.ApprovalApproved, false, true, http.StatusBadGateway, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1000}, answer(budgetAnthropic), func(o *Options) {
				o.Policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost},
					HostRules: exactModelRules(anthropicHost, "/v1/messages")})
			})
			cp := newHCCP(t, g.p)
			cp.newState = tc.state
			if tc.down {
				g.up.Close()
			}
			ctx := t.Context()
			if tc.abort {
				hostCallSecond = time.Second // a 90 s window: the client's 100 ms deadline is what ends the wait
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(budgetMsgBody)).WithContext(ctx)
			g.p.serveMITMRequest(rec, req, anthropicHost, 443)
			if rec.Code != tc.code {
				t.Fatalf("status %d body %s, want %d", rec.Code, rec.Body, tc.code)
			}
			if got := rec.Header().Get(egressHeaderDetail); !strings.Contains(got, tc.said) {
				t.Fatalf("detail %q, want it to say %q", got, tc.said)
			}
			if g.hits.Load() != 0 {
				t.Fatalf("upstream hits = %d, want 0", g.hits.Load())
			}
			wantUntouchedBudget(t, g)
		})
	}
}

// The Bedrock re-sign door: a call the upstream drops after the whole request went out ends the budget; an
// exact-held one that is declined, or approved and then fails to dial, does not.
func TestModelBudgetBedrockDoorSent(t *testing.T) {
	const target = "/model/anthropic.claude-x/invoke"
	hdr := map[string]string{"Content-Type": "application/json"}
	build := func(t *testing.T, state types.ApprovalState, dialFails *atomic.Bool) *sigv4Harness {
		h := newSigV4HarnessWith(t, func(o *Options) {
			o.Policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: sigv4HostPorts(),
				HostRules: exactModelRules(sigv4Bedrock, target)})
			next := o.Dial
			o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dialFails.Load() {
					return nil, errors.New("dial: refused")
				}
				return next(ctx, network, addr)
			}
		})
		h.p.budget = newModelBudget(&ModelBudgetConfig{MaxTokens: 1000}, time.Now)
		cp := newHCCP(t, h.p)
		cp.newState = state
		return h
	}
	// warm signs one call on another service, so the role credentials are cached before any dial is made to fail.
	warm := func(t *testing.T, h *sigv4Harness) {
		t.Helper()
		if rec := h.send(t, sandboxRequest(t, http.MethodGet, sigv4S3, "/", "", nil, "", "s3", "us-east-1", ""), sigv4S3); rec.Code != http.StatusOK {
			t.Fatalf("warm call: status %d body %s", rec.Code, rec.Body)
		}
	}
	t.Run("the upstream drops a whole request", func(t *testing.T) {
		var dialFails atomic.Bool
		h := build(t, types.ApprovalApproved, &dialFails)
		h.respond = resetsAfterBody(t)
		rec := h.send(t, sgwRequest(t, sigv4Bedrock, target, `{}`, hdr), sigv4Bedrock)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d body %s, want 502", rec.Code, rec.Body)
		}
		if done, cause := h.p.budget.exhausted(); !done || cause != budgetUncountedEarlierCause {
			t.Fatalf("exhausted = %v (%q), want an ended budget", done, cause)
		}
	})
	for _, tc := range []struct {
		name  string
		state types.ApprovalState
		fail  bool
	}{
		{"declined", types.ApprovalDenied, false},
		{"the dial fails after approval", types.ApprovalApproved, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dialFails atomic.Bool
			h := build(t, tc.state, &dialFails)
			warm(t, h)
			before := len(h.arrivals())
			dialFails.Store(tc.fail)
			h.send(t, sgwRequest(t, sigv4Bedrock, target, `{}`, hdr), sigv4Bedrock)
			if n := len(h.arrivals()) - before; n != 0 {
				t.Fatalf("AWS saw %d requests, want none", n)
			}
			if done, cause := h.p.budget.exhausted(); done || h.p.budget.spent != 0 {
				t.Fatalf("exhausted = %v (%q) spent %d, want an untouched budget", done, cause, h.p.budget.spent)
			}
		})
	}
}

// bufferedConn reads through br, which has already read ahead of the connection.
type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.br.Read(b) }

// serveFramesThenReset answers an HTTP/1 request with HTTP/2 frames, as a peer that speaks only HTTP/2 does, and
// an HTTP/2 request by reading all of it and resetting the stream.
func serveFramesThenReset(tc *tls.Conn) {
	br := bufio.NewReader(tc)
	if pre, err := br.Peek(len(http2.ClientPreface)); err != nil || string(pre) != http2.ClientPreface {
		if awaitRequest(br) {
			_, _ = tc.Write([]byte(fieldReportFrames))
			drain(tc, br)
		}
		return
	}
	//lint:ignore SA1019 net/http's server, like its client, speaks HTTP/2 over TLS only after ALPN selected h2
	(&http2.Server{}).ServeConn(bufferedConn{tc, br}, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		panic(http.ErrAbortHandler)
	})})
}

// A request written as HTTP/1 to a peer that speaks only HTTP/2 was not run, so its refusal is not charged. Only
// the HTTP/2 resend's own write counts: one written in full and then reset ends the budget. A POST whose first
// outcome is unknown is not resent unless it carries an Idempotency-Key, so only that one has a resend to charge.
func TestModelBudgetH2MismatchCharge(t *testing.T) {
	t.Run("an HTTP/1 POST with an idempotency key to a peer that speaks only HTTP/2, resent and reset", func(t *testing.T) {
		peer := startTLSPeer(t, noALPNConfig(t), serveFramesThenReset)
		g := newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1000}, answer(budgetAnthropic), func(o *Options) {
			o.Dial = redirectDial(peer)
			o.Scanner = scanEngine(t, "alert", scanTestSecret) // a scanned body is sent from a buffer, so the resend can rebuild it
		})
		r := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(budgetMsgBody))
		r.Header.Set("Idempotency-Key", "k1")
		g.p.serveMITMRequest(httptest.NewRecorder(), r, anthropicHost, 443)
		if done, cause := g.p.budget.exhausted(); !done || cause != budgetUncountedEarlierCause {
			t.Fatalf("exhausted = %v (%q), want an ended budget: the resend was written in full", done, cause)
		}
	})
	t.Run("an HTTP/1 POST to a peer that speaks only HTTP/2, not resent", func(t *testing.T) {
		peer := startTLSPeer(t, noALPNConfig(t), serveFramesThenReset)
		g := newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1000}, answer(budgetAnthropic), func(o *Options) {
			o.Dial = redirectDial(peer)
			o.Scanner = scanEngine(t, "alert", scanTestSecret)
		})
		g.post(anthropicHost, "/v1/messages", budgetMsgBody)
		wantUntouchedBudget(t, g)
	})
	t.Run("an exact send that meets HTTP/2 frames", func(t *testing.T) {
		peer := startTLSPeer(t, noALPNConfig(t), serveFramesThenReset)
		g := newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1000}, answer(budgetAnthropic), func(o *Options) {
			o.Dial = redirectDial(peer)
			o.Policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost},
				HostRules: exactModelRules(anthropicHost, "/v1/messages")})
		})
		newHCCP(t, g.p).newState = types.ApprovalApproved
		g.post(anthropicHost, "/v1/messages", budgetMsgBody)
		wantUntouchedBudget(t, g)
	})
	t.Run("plain http to a peer that speaks only HTTP/2", func(t *testing.T) {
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
					defer c.Close()
					br := bufio.NewReader(c)
					if awaitRequest(br) {
						_, _ = c.Write([]byte(fieldReportFrames))
						_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
						_, _ = io.Copy(io.Discard, br)
					}
				}()
			}
		}()
		p, _ := localModelProxy(t, ln.Addr().String(), nil, types.LocalModelSettings{})
		p.budget = newModelBudget(&ModelBudgetConfig{MaxTokens: 1000}, time.Now)
		req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"v1/messages", strings.NewReader(`{"model":"`+localModelName+`","messages":[]}`))
		req.Header.Set("X-Api-Key", "wardyn-proxy-injected")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("status %d body %s, want a refusal", rec.Code, rec.Body)
		}
		if done, cause := p.budget.exhausted(); done || p.budget.spent != 0 {
			t.Fatalf("exhausted = %v (%q) spent %d, want an untouched budget", done, cause, p.budget.spent)
		}
	})
}

// A request with no body that fails at the flush with nothing written has already reported its write to the
// trace: net/http reports the write before it flushes. If the retry then fails before it writes, nothing left the
// proxy, so the call is not charged. A body the proxy wraps makes net/http flush the
// headers first, so a failed flush there is already a failed write.
func TestModelBudgetSmallRequestRetryFailsBeforeWriting(t *testing.T) {
	var d staleDialer
	var noDial atomic.Bool
	g := newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1_000_000}, answer(budgetAnthropic), func(o *Options) {
		next := o.Dial
		d.next = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if noDial.Load() {
				return nil, errors.New("dial: refused")
			}
			return next(ctx, network, addr)
		}
		o.Dial = d.dial
		o.Scanner = scanEngine(t, "alert", scanTestSecret) // a scanned body is sent from a buffer, which the transport can replay
	})
	if rec := g.post(anthropicHost, "/v1/messages", ""); rec.Code != http.StatusOK {
		t.Fatalf("the first call: status %d, want 200", rec.Code)
	}
	spent := g.p.budget.spent // the answered call's tokens
	d.goStale()
	noDial.Store(true)
	if rec := g.post(anthropicHost, "/v1/messages", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("the second call: status %d, want 502", rec.Code)
	}
	if g.hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", g.hits.Load())
	}
	if done, cause := g.p.budget.exhausted(); done || g.p.budget.spent != spent {
		t.Fatalf("exhausted = %v (%q) spent %d, want the budget as the first call left it (%d)", done, cause, g.p.budget.spent, spent)
	}
}

// A request with an idempotency key is written in full on a reused connection, the server closes that connection
// without answering, and net/http sends the request again; the new dial is refused. The first attempt's write
// still counts, so the budget ends.
func TestModelBudgetKeyedRequestWrittenThenReplayRefused(t *testing.T) {
	var d staleDialer
	var noDial atomic.Bool
	var g *budgetRig
	drop := resetsAfterBody(t)
	g = newBudgetRigWith(t, &ModelBudgetConfig{MaxTokens: 1_000_000}, func(w http.ResponseWriter, r *http.Request) {
		if g.hits.Load() == 1 { // the rig counted this call before it got here
			_, _ = w.Write([]byte(budgetAnthropic))
			return
		}
		noDial.Store(true) // the connection closes with this call, so the replay's dial finds the door shut
		drop(w, r)
	}, func(o *Options) {
		next := o.Dial
		d.next = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if noDial.Load() {
				return nil, errors.New("dial: refused")
			}
			return next(ctx, network, addr)
		}
		o.Dial = d.dial
		o.Scanner = scanEngine(t, "alert", scanTestSecret) // a scanned body is sent from a buffer, which the transport can replay
	})
	if rec := g.post(anthropicHost, "/v1/messages", ""); rec.Code != http.StatusOK {
		t.Fatalf("the first call: status %d, want 200", rec.Code)
	}
	if done, _ := g.p.budget.exhausted(); done {
		t.Fatal("the answered call ended the budget")
	}
	req := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(`{"model":"claude-x","messages":[]}`))
	req.Header.Set("Idempotency-Key", "k-1")
	rec := httptest.NewRecorder()
	g.p.serveMITMRequest(rec, req, anthropicHost, 443)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("the keyed call: status %d, want 502", rec.Code)
	}
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("dials = %d, want 1: the keyed call did not reuse a connection", n)
	}
	if g.hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2", g.hits.Load())
	}
	if done, cause := g.p.budget.exhausted(); !done || cause != budgetUncountedEarlierCause {
		t.Fatalf("exhausted = %v (%q), want an ended budget", done, cause)
	}
}

// A request net/http may send again after writing all of it keeps what an earlier attempt set.
func TestResentAfterWrite(t *testing.T) {
	for _, tc := range []struct {
		method string
		header string
		want   bool
	}{
		{http.MethodPost, "", false},
		{http.MethodPost, "Idempotency-Key", true},
		{http.MethodPost, "X-Idempotency-Key", true},
		{http.MethodGet, "", true},
		{http.MethodPut, "", false},
	} {
		req := httptest.NewRequest(tc.method, "https://"+anthropicHost+"/v1/messages", nil)
		if tc.header != "" {
			req.Header[tc.header] = nil
		}
		if got := resentAfterWrite(req); got != tc.want {
			t.Errorf("%s with %q: %v, want %v", tc.method, tc.header, got, tc.want)
		}
	}
}
