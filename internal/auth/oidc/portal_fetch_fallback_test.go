// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package oidc

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
)

// downFirst makes every dial to the down address fail, records the addresses dialled, and leaves the rest to the
// harness's own seam.
func downFirst(down string, dialled *[]string, mu *sync.Mutex) func(*PortalIssuersOptions) {
	return func(o *PortalIssuersOptions) {
		next := o.dial
		o.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			*dialled = append(*dialled, addr)
			mu.Unlock()
			if strings.HasPrefix(addr, down+":") {
				return nil, errors.New("connection refused")
			}
			return next(ctx, network, addr)
		}
	}
}

func TestPortalFetch_DirectDialFallsBackToReachableAddress(t *testing.T) {
	var (
		dialled []string
		mu      sync.Mutex
	)
	h := newPortalHarness(t, "example.com", true, "/oauth2/a", downFirst("8.8.4.4", &dialled, &mu))
	h.setLookup(func(string) []net.IP { return []net.IP{net.ParseIP("8.8.4.4"), portalPublicIP} })
	h.mustAdmit(h.token(h.accessClaims()))
	if len(dialled) < 2 || dialled[0] != "8.8.4.4:"+h.idp.port() || dialled[1] != "8.8.8.8:"+h.idp.port() {
		t.Fatalf("dials = %v, want the down address first, then the reachable one", dialled)
	}
}

func TestPortalFetch_RefusedAddressAnywhereInAnswerPreventsEveryDial(t *testing.T) {
	var (
		dialled []string
		mu      sync.Mutex
	)
	h := newPortalHarness(t, "example.com", true, "/oauth2/a", downFirst("8.8.4.4", &dialled, &mu))
	h.setLookup(func(string) []net.IP {
		return []net.IP{net.ParseIP("8.8.4.4"), portalPublicIP, net.ParseIP("127.0.0.1")}
	})
	h.wantUnavailable(h.token(h.accessClaims()), portalCauseAddressRefused)
	if !slices.Equal(dialled, nil) {
		t.Fatalf("dials = %v, want none when any address in the answer is refused", dialled)
	}
}
