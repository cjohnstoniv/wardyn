// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dnsCountingResolver answers a public address (or err, for its first failFirst calls) and counts its calls.
type dnsCountingResolver struct {
	calls     atomic.Int32
	failFirst int32
}

func (c *dnsCountingResolver) LookupIP(string) ([]net.IP, error) {
	if n := c.calls.Add(1); n <= c.failFirst {
		return nil, errors.New("lookup failed")
	}
	return []net.IP{net.ParseIP("93.184.216.34")}, nil
}

func TestCachedResolver_AFailedLookupIsNotKept(t *testing.T) {
	next := &dnsCountingResolver{failFirst: 1}
	c := newCachedResolver(next, time.Now)
	if _, err := c.LookupIP("a.example.com"); err == nil {
		t.Fatal("the first lookup failed upstream, want its error")
	}
	if ips, err := c.LookupIP("a.example.com"); err != nil || len(ips) != 1 {
		t.Fatalf("second lookup = %v, %v, want one address", ips, err)
	}
	if _, err := c.LookupIP("a.example.com"); err != nil {
		t.Fatal(err)
	}
	if n := next.calls.Load(); n != 2 {
		t.Errorf("the resolver was asked %d times, want 2 (the failure is not kept, the answer is)", n)
	}
}

func TestCachedResolver_StartsEmptyPastTheBound(t *testing.T) {
	c := newCachedResolver(&dnsCountingResolver{}, time.Now)
	for i := 0; i < dnsCacheMax; i++ {
		if _, err := c.LookupIP(fmt.Sprintf("h%d.example.com", i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.answers) != dnsCacheMax {
		t.Fatalf("%d answers held, want %d", len(c.answers), dnsCacheMax)
	}
	if _, err := c.LookupIP("one-more.example.com"); err != nil {
		t.Fatal(err)
	}
	if len(c.answers) != 1 {
		t.Errorf("%d answers held past the bound, want 1", len(c.answers))
	}
}

// An answer is reused for dnsCacheTTL on an injected clock and no longer: the lookup is repeated at the cap, not
// before it.
func TestCachedResolver_AnAnswerIsKeptForTheCapOnly(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	next := &dnsCountingResolver{}
	c := newCachedResolver(next, func() time.Time { return now })
	lookup := func() {
		t.Helper()
		if _, err := c.LookupIP("ttl.example.com"); err != nil {
			t.Fatal(err)
		}
	}
	lookup()
	now = now.Add(dnsCacheTTL - time.Nanosecond)
	lookup()
	if n := next.calls.Load(); n != 1 {
		t.Fatalf("%d lookups just inside the cap, want 1", n)
	}
	now = now.Add(time.Nanosecond)
	lookup()
	if n := next.calls.Load(); n != 2 {
		t.Errorf("%d lookups at the cap, want 2", n)
	}
	if dnsCacheTTL != 30*time.Second {
		t.Errorf("dnsCacheTTL = %v, want 30s", dnsCacheTTL)
	}
}

// An empty answer is not kept, like an error.
func TestCachedResolver_AnEmptyAnswerIsNotKept(t *testing.T) {
	calls := 0
	c := newCachedResolver(lookupFunc(func(string) ([]net.IP, error) { calls++; return nil, nil }), time.Now)
	for i := 0; i < 2; i++ {
		if _, err := c.LookupIP("empty.example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || len(c.answers) != 0 {
		t.Errorf("%d lookups and %d answers held for two empty answers, want 2 and 0", calls, len(c.answers))
	}
}

// Forgetting a dialed answer drops that host's entry only, and only while it is still the answer that was dialed.
func TestCachedResolver_ForgetDialedDropsOnlyThatHost(t *testing.T) {
	next := &dnsCountingResolver{}
	c := newCachedResolver(next, time.Now)
	for _, h := range []string{"dead.example.com", "live.example.com"} {
		if _, err := c.LookupIP(h); err != nil {
			t.Fatal(err)
		}
	}
	dialed := []net.IP{net.ParseIP("93.184.216.34")}
	c.forgetDialed("Dead.Example.com.", []net.IP{net.ParseIP("203.0.113.9")}) // a refreshed, different answer
	if len(c.answers) != 2 {
		t.Fatalf("%d answers held after forgetting addresses that were not cached, want 2", len(c.answers))
	}
	c.forgetDialed("Dead.Example.com.", dialed)
	if _, ok := c.answers["dead.example.com"]; ok || len(c.answers) != 1 {
		t.Fatalf("answers = %v, want only live.example.com", c.answers)
	}
	if _, err := c.LookupIP("live.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LookupIP("dead.example.com"); err != nil {
		t.Fatal(err)
	}
	if n := next.calls.Load(); n != 3 {
		t.Errorf("%d lookups, want 3 (the dropped host is looked up again, the other is not)", n)
	}
}

func TestNetResolver_ALookupIsBounded(t *testing.T) {
	if dnsLookupTimeout != 10*time.Second {
		t.Fatalf("dnsLookupTimeout = %v, want 10s", dnsLookupTimeout)
	}
	n := netResolver{
		r: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		timeout: 200 * time.Millisecond,
	}
	done := make(chan error, 1)
	go func() {
		_, err := n.LookupIP("never.example")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a lookup that never answered returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the lookup was not bounded by its timeout")
	}
}

// hijackableRecorder lets a CONNECT reach its dial; the tests here never get past a failed dial, so
// Hijack is never reached.
type hijackableRecorder struct{ *httptest.ResponseRecorder }

func (hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("not hijackable")
}

// A dial that fails drops the host's cached answer, so the next request looks the host up again
// instead of reusing the dead address for up to dnsCacheTTL.
func TestProxy_ADialFailureDropsTheCachedAnswer(t *testing.T) {
	newDead := func() (*Proxy, *dnsCountingResolver) {
		res := &dnsCountingResolver{}
		p := newProxy(Options{
			RunID:    uuid.New(),
			Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"dead.example.com"}}),
			Sink:     &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
			Resolver: res,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("connection refused")
			},
		})
		return p, res
	}
	t.Run("connect", func(t *testing.T) {
		p, res := newDead()
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodConnect, "http://dead.example.com:443", nil)
			req.Host = "dead.example.com:443"
			p.ServeHTTP(hijackableRecorder{httptest.NewRecorder()}, req)
		}
		if n := res.calls.Load(); n != 2 {
			t.Errorf("%d lookups for two failed tunnels, want 2", n)
		}
	})
	t.Run("plain", func(t *testing.T) {
		p, res := newDead()
		for i := 0; i < 2; i++ {
			p.ServeHTTP(httptest.NewRecorder(), mustAbsReq(t, http.MethodGet, "http://dead.example.com/", ""))
		}
		if n := res.calls.Load(); n != 2 {
			t.Errorf("%d lookups for two failed requests, want 2", n)
		}
	})
}
