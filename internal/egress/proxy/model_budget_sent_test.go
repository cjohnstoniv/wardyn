// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// A model call ends the token budget unanswered only when the transport wrote the whole request to the upstream
// on some attempt (model_usage.go sentSignal). These cases drive that rule on the terminated model route, the
// exact-held send and the Bedrock re-sign door.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// An exact-held model call reads its body to hold it. One a person declines, one the client walks away from and
// one whose dial fails after approval were never sent, so none is charged.
func TestModelBudgetExactHeldCallNeverSent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state types.ApprovalState
		abort bool // the client gives up while the call is held
		down  bool // the upstream is gone when the approved call dials
		code  int
	}{
		{"declined", types.ApprovalDenied, false, false, http.StatusForbidden},
		{"abandoned", types.ApprovalPending, true, false, 0},
		{"the dial fails after approval", types.ApprovalApproved, false, true, http.StatusBadGateway},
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
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
				defer cancel()
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(budgetMsgBody)).WithContext(ctx)
			g.p.serveMITMRequest(rec, req, anthropicHost, 443)
			if tc.code != 0 && rec.Code != tc.code {
				t.Fatalf("status %d body %s, want %d", rec.Code, rec.Body, tc.code)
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
