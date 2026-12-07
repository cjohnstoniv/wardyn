// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	deadAddr = "93.184.216.34"
	goodAddr = "93.184.216.35"
)

// dialRecorder records the addresses a stub dial was asked for, in order.
type dialRecorder struct {
	mu   sync.Mutex
	got  []string
	dial func(ctx context.Context, addr string) (net.Conn, error)
}

func (d *dialRecorder) Dial(ctx context.Context, _, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.got = append(d.got, addr)
	d.mu.Unlock()
	return d.dial(ctx, addr)
}

func (d *dialRecorder) addrs() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.got, " ")
}

// A host that resolves to several vetted addresses yields all of them, in the resolver's order.
func TestEgressTarget_NamesEveryVettedAddress(t *testing.T) {
	p := newProxy(Options{
		RunID:    uuid.New(),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"multi.example.com"}}),
		Sink:     &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
		Resolver: fakeResolver{m: map[string][]net.IP{"multi.example.com": ips(deadAddr, goodAddr)}},
	})
	got, _, err := p.egressTarget("multi.example.com", 443)
	if err != nil {
		t.Fatal(err)
	}
	if want := deadAddr + ":443" + dialTargetSep + goodAddr + ":443"; got != want {
		t.Errorf("target = %q, want %q", got, want)
	}
}

// A first address that refuses does not fail the request: the next vetted one answers.
func TestProxy_RequestSucceedsWhenTheFirstVettedAddressRefuses(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer up.Close()
	rec := &dialRecorder{dial: func(ctx context.Context, addr string) (net.Conn, error) {
		if addr == deadAddr+":80" {
			return nil, errors.New("connect: network is unreachable")
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", up.Listener.Addr().String())
	}}
	p := newProxy(Options{
		RunID:    uuid.New(),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"multi.example.com"}}),
		Sink:     &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
		Resolver: fakeResolver{m: map[string][]net.IP{"multi.example.com": ips(deadAddr, goodAddr)}},
		Dial:     rec.Dial,
	})
	w := httptest.NewRecorder()
	p.ServeHTTP(w, mustAbsReq(t, http.MethodGet, "http://multi.example.com/", ""))
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("status %d body %q, want 200 ok", w.Code, w.Body.String())
	}
	if got, want := rec.addrs(), deadAddr+":80 "+goodAddr+":80"; got != want {
		t.Errorf("dialed %q, want %q (the refused address first, then the next)", got, want)
	}
}

// blockUntilDone is a dial that never answers: it returns when its context ends.
func blockUntilDone(ctx context.Context, _ string) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// An address that never answers cannot use the whole budget: the first attempt is cut off before the overall
// deadline, and the second, the last address, gets everything up to it. Absolute deadlines are compared, so a slow
// scheduler cannot change the outcome; the outer deadline is only a guard against a hang.
func TestDialVetted_ABlackholedFirstAddressStillReachesTheSecond(t *testing.T) {
	var mu sync.Mutex
	var deadlines []time.Time
	rec := &dialRecorder{dial: func(ctx context.Context, addr string) (net.Conn, error) {
		if d, ok := ctx.Deadline(); ok {
			mu.Lock()
			deadlines = append(deadlines, d)
			mu.Unlock()
		}
		if addr == deadAddr+":443" {
			return blockUntilDone(ctx, addr)
		}
		c, _ := net.Pipe()
		return c, nil
	}}
	p := newProxy(Options{RunID: uuid.New(), Dial: rec.Dial})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	overall, _ := ctx.Deadline()
	conn, err := p.dialVetted(ctx, "tcp", dialTarget(ips(deadAddr, goodAddr), 443), "multi.example.com")
	if err != nil {
		t.Fatalf("dial: %v, want the second address to answer", err)
	}
	_ = conn.Close()
	if got, want := rec.addrs(), deadAddr+":443 "+goodAddr+":443"; got != want {
		t.Errorf("dialed %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deadlines) != 2 {
		t.Fatalf("%d attempt deadlines, want 2", len(deadlines))
	}
	if !deadlines[0].Before(overall) {
		t.Errorf("the blackholed address's deadline %s is not before the overall deadline %s", deadlines[0], overall)
	}
	if !deadlines[1].Equal(overall) {
		t.Errorf("the second address's deadline %s, want the overall deadline %s", deadlines[1], overall)
	}
}

// The proxy's own dial budget bounds the addresses together when the context has no deadline of its own, and a
// caller's deadline that ends sooner wins.
func TestDialVetted_TheBudgetIsTheCallersOrTheDialers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
		ctx    time.Duration // 0 = no deadline
	}{
		{"the dialer's own budget", 100 * time.Millisecond, 0},
		{"the context's deadline", time.Hour, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &dialRecorder{dial: blockUntilDone}
			p := newProxy(Options{RunID: uuid.New(), Dial: rec.Dial})
			p.dialBudget = tc.budget
			ctx := context.Background()
			if tc.ctx > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctx)
				defer cancel()
			}
			start := time.Now()
			_, err := p.dialVetted(ctx, "tcp", dialTarget(ips(deadAddr, goodAddr), 443), "multi.example.com")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want the deadline", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %s, want about 100ms", took)
			}
			if got, want := rec.addrs(), deadAddr+":443 "+goodAddr+":443"; got != want {
				t.Errorf("dialed %q, want each address given its share: %q", got, want)
			}
		})
	}
}

// pairResolver answers two addresses (or one) on its first lookup and two others on every later one, and counts lookups.
type pairResolver struct {
	calls atomic.Int32
	one   bool // the first answer is one address
}

func (r *pairResolver) LookupIP(string) ([]net.IP, error) {
	if r.calls.Add(1) == 1 {
		if r.one {
			return ips(deadAddr), nil
		}
		return ips(deadAddr, goodAddr), nil
	}
	return ips("93.184.216.40", "93.184.216.41"), nil
}

// dualTimeoutBudget is the two-address dial budget of the all-timeout case. It is long enough that a slow scheduler
// cannot let the budget lapse before the first address's share starts, which would change the lookup count.
const dualTimeoutBudget = 400 * time.Millisecond

// A dial drops the cached answer when every address was tried and failed on its own, including at the dialer's own
// timeout, and only while that answer is still the one dialed. The caller's cancel or deadline never drops it.
func TestDialVetted_ForgetsTheCachedAnswerOnlyWhenEveryAddressFailed(t *testing.T) {
	const host = "multi.example.com"
	refused := func(context.Context, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	for _, tc := range []struct {
		name       string
		dial       func(context.Context, string) (net.Conn, error)
		ctx        func() (context.Context, context.CancelFunc)
		wantLookup int32 // lookups after a second one made to see whether the answer was kept
		one        bool  // the host resolves to one address, and the dial has a 50ms budget of its own (or the context's, if sooner)
		beforeDial func(c *cachedResolver)
		budget     time.Duration // the dial's own budget, for two addresses
	}{
		{name: "every address refused", dial: refused, wantLookup: 2},
		{name: "one address refused", dial: refused, one: true, wantLookup: 2},
		{name: "one address timed out at the dialer's own limit", dial: blockUntilDone, one: true, wantLookup: 2},
		{name: "every address timed out at the dialer's own limit", dial: blockUntilDone, wantLookup: 2, budget: dualTimeoutBudget},
		{name: "the caller's deadline ended the attempt", dial: blockUntilDone, one: true, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 20*time.Millisecond)
		}, wantLookup: 1},
		{name: "the second answers", dial: func(_ context.Context, addr string) (net.Conn, error) {
			if addr == deadAddr+":443" {
				return nil, errors.New("connection refused")
			}
			c, _ := net.Pipe()
			return c, nil
		}, wantLookup: 1},
		{name: "the caller cancelled mid-dial", dial: blockUntilDone, ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(20*time.Millisecond, cancel)
			return ctx, cancel
		}, wantLookup: 1},
		{name: "the budget ended before any address was tried", dial: refused, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}, wantLookup: 1},
		{name: "the answer was refreshed while this dial ran", dial: refused, wantLookup: 1, beforeDial: func(c *cachedResolver) {
			c.mu.Lock()
			c.answers[host] = cachedAnswer{ips: ips("93.184.216.40", "93.184.216.41"), at: time.Now()}
			c.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &pairResolver{one: tc.one}
			dial := tc.dial
			p := newProxy(Options{RunID: uuid.New(), Resolver: res})
			if tc.one {
				p.dialBudget = 50 * time.Millisecond
			}
			if tc.budget > 0 {
				p.dialBudget = tc.budget
			}
			p.dial = func(ctx context.Context, _, addr string) (net.Conn, error) {
				if tc.beforeDial != nil {
					tc.beforeDial(p.res.(*cachedResolver))
				}
				return dial(ctx, addr)
			}
			first, _ := p.res.LookupIP(host) // fills the cache
			ctx, cancel := context.Background(), context.CancelFunc(func() {})
			if tc.ctx != nil {
				ctx, cancel = tc.ctx()
			}
			defer cancel()
			conn, _ := p.dialVetted(ctx, "tcp", dialTarget(first, 443), host)
			if conn != nil {
				_ = conn.Close()
			}
			_, _ = p.res.LookupIP(host)
			if got := res.calls.Load(); got != tc.wantLookup {
				t.Errorf("%d lookups, want %d", got, tc.wantLookup)
			}
		})
	}
}
