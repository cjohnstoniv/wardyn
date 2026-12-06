// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// dnsCacheTTL is how long one lookup's answer is reused. The guard vets the answer on every use, as it vets
// a fresh one, so the cache saves only the lookup: it never admits an address the guard would refuse.
const dnsCacheTTL = 30 * time.Second

// dnsCacheMax bounds the hosts held; past it the cache starts empty again.
const dnsCacheMax = 4096

// cachedResolver answers a host from its last successful lookup for dnsCacheTTL, and shares one lookup among
// the callers that miss together. A failed or empty lookup is never kept.
type cachedResolver struct {
	next   resolver
	now    func() time.Time
	flight singleflight.Group

	mu      sync.Mutex
	answers map[string]cachedAnswer
}

type cachedAnswer struct {
	ips []net.IP
	at  time.Time
}

func newCachedResolver(next resolver, now func() time.Time) *cachedResolver {
	return &cachedResolver{next: next, now: now, answers: make(map[string]cachedAnswer)}
}

func (c *cachedResolver) LookupIP(host string) ([]net.IP, error) {
	key := strings.TrimSuffix(strings.ToLower(host), ".")
	if ips, ok := c.cached(key); ok {
		return ips, nil
	}
	v, err, _ := c.flight.Do(key, func() (any, error) {
		if ips, ok := c.cached(key); ok { // a lookup that ended while this caller was on its way in
			return ips, nil
		}
		ips, err := c.next.LookupIP(host)
		if err != nil || len(ips) == 0 {
			return ips, err
		}
		c.mu.Lock()
		if len(c.answers) >= dnsCacheMax {
			clear(c.answers)
		}
		c.answers[key] = cachedAnswer{ips: slices.Clone(ips), at: c.now()}
		c.mu.Unlock()
		return ips, nil
	})
	ips, _ := v.([]net.IP)
	return slices.Clone(ips), err
}

// cached returns key's answer while it is younger than dnsCacheTTL.
func (c *cachedResolver) cached(key string) ([]net.IP, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.answers[key]
	if !ok || c.now().Sub(a.at) >= dnsCacheTTL {
		return nil, false
	}
	return slices.Clone(a.ips), true
}

// forgetDialed drops host's answer, so the next lookup asks the resolver again, but only while the cached answer
// is still the one that was dialed: a lookup that refreshed it since, to other addresses, is not this dial's to undo.
func (c *cachedResolver) forgetDialed(host string, dialed []net.IP) {
	key := strings.TrimSuffix(strings.ToLower(host), ".")
	c.mu.Lock()
	defer c.mu.Unlock()
	if a, ok := c.answers[key]; ok && slices.EqualFunc(a.ips, dialed, net.IP.Equal) {
		delete(c.answers, key)
	}
}

// dialVetted dials target, the addresses vetted for host (dialTarget), in order, and returns the first
// connection that opens.
//
// The overall budget, for one address as for several, is the caller's context deadline or, when the dial is the
// proxy's own, its dialBudget, whichever ends first; none when neither is known, and then each attempt has only its
// dialer's own timeout. Each attempt gets what remains of the budget divided by the addresses left, so an address
// that never answers cannot use the budget the others need.
//
// When every address was tried and failed, host's cached answer is dropped (if it is still the one dialed), so the
// next request looks host up again instead of reusing dead addresses until dnsCacheTTL ends. That includes an
// attempt that ran into the dialer's own limit, its per-attempt timeout or dialBudget. A cancel, a disconnect or the
// caller's own deadline running out is no evidence about the addresses, so the answer stays. The error is the last one.
func (p *Proxy) dialVetted(ctx context.Context, network, target, host string) (net.Conn, error) {
	addrs := strings.Split(target, dialTargetSep)
	caller := ctx
	var deadline time.Time
	bounded := false
	deadline, bounded = ctx.Deadline()
	if p.dialBudget > 0 {
		if end := time.Now().Add(p.dialBudget); !bounded || end.Before(deadline) {
			deadline, bounded = end, true
		}
	}
	if bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	var conn net.Conn
	var err error
	tried := 0
	for i, addr := range addrs {
		actx, cancel := ctx, context.CancelFunc(func() {})
		if bounded {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			actx, cancel = context.WithTimeout(ctx, remaining/time.Duration(len(addrs)-i))
		}
		conn, err = p.dial(actx, network, addr)
		cancel()
		tried++
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break // the budget or the caller ended it: the next address would fail the same way
		}
	}
	callerDeadline, callerBounded := caller.Deadline()
	callerEnded := caller.Err() != nil || (callerBounded && !time.Now().Before(callerDeadline))
	if c, ok := p.res.(*cachedResolver); ok && tried == len(addrs) && !callerEnded {
		c.forgetDialed(host, dialedIPs(addrs))
	}
	if err == nil { // the budget was spent before an address was tried
		if err = ctx.Err(); err == nil {
			err = context.DeadlineExceeded
		}
	}
	return nil, err
}

// dialedIPs is the addresses of a dial target's "ip:port" forms.
func dialedIPs(addrs []string) []net.IP {
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if h, _, err := net.SplitHostPort(a); err == nil {
			ips = append(ips, net.ParseIP(h))
		}
	}
	return ips
}
