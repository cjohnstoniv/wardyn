// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/audit"
)

// A walk of the forwarded chain past either bound before the client is found is not
// a real proxy path; the request keeps its TCP peer.
const (
	maxForwardedHops  = 32
	maxForwardedBytes = 2048
)

// ParseTrustedProxies reads WARDYN_TRUSTED_PROXIES: comma-separated CIDRs.
// A zero-length prefix would trust every peer, which is exactly the forgeable
// header routes.go refuses, so it is an error.
func ParseTrustedProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(list, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("WARDYN_TRUSTED_PROXIES: %q is not a CIDR: %w", f, err)
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("WARDYN_TRUSTED_PROXIES: %q trusts every address; list only your proxies", f)
		}
		// Peers and hops are unmapped before the compare, so a 4-in-6 prefix
		// would parse yet never match.
		if p.Addr().Is4In6() {
			return nil, fmt.Errorf("WARDYN_TRUSTED_PROXIES: %q is an IPv4-mapped IPv6 prefix, which never matches; list the IPv4 CIDR instead", f)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// trustedProxyClient replaces r.RemoteAddr with the client a trusted proxy
// reported, and stamps the TCP peer on every audit row the request writes as
// data.proxy_peer. With no trusted proxies configured it is the identity.
func (s *Server) trustedProxyClient(next http.Handler) http.Handler {
	if len(s.cfg.TrustedProxies) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client, ok := forwardedClient(r.RemoteAddr, r.Header.Values("X-Forwarded-For"), s.cfg.TrustedProxies); ok {
			r = r.WithContext(audit.WithProxyPeer(r.Context(), r.RemoteAddr))
			r.RemoteAddr = client
		}
		next.ServeHTTP(w, r)
	})
}

// forwardedClient is the chain rule. Headers count only when the TCP peer is
// trusted; the chain is walked right to left, from the hop the peer itself
// appended, and the first address outside the trusted list is the client.
// Everything left of it was written by that client and is never read, nor
// counted. A client past the walk's bounds, a malformed hop met before it, or a
// chain made only of trusted addresses keeps the peer (ok false).
func forwardedClient(peer string, xff []string, trusted []netip.Prefix) (string, bool) {
	host := peer
	if h, _, err := net.SplitHostPort(peer); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !inPrefixes(addr.Unmap(), trusted) || len(xff) == 0 {
		return "", false
	}
	raw := strings.Join(xff, ",")
	end := len(raw)
	for range maxForwardedHops {
		start := strings.LastIndexByte(raw[:end], ',') + 1
		if len(raw)-start > maxForwardedBytes {
			return "", false
		}
		a, ok := forwardedHop(strings.TrimSpace(raw[start:end]))
		if !ok {
			return "", false
		}
		if !inPrefixes(a, trusted) {
			return a.String(), true
		}
		if start == 0 {
			break
		}
		end = start - 1
	}
	return "", false
}

// limitedBroadcast is the IPv4 all-hosts broadcast address, which names no client.
var limitedBroadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// forwardedHop accepts an address, or an address with a port (some cloud
// gateways append one). A zone, a hostname or "unknown" is malformed, and so
// is a loopback, unspecified, multicast or broadcast address: no remote client has one, and a
// loopback source_ip would satisfy the local-mode loopback-peer gate. A link-local address stays
// accepted: a client on the gateway's own segment can have one.
func forwardedHop(h string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(h)
	if err != nil {
		ap, perr := netip.ParseAddrPort(h)
		if perr != nil {
			return netip.Addr{}, false
		}
		a = ap.Addr()
	}
	a = a.Unmap()
	if a.Zone() != "" || a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || a == limitedBroadcast {
		return netip.Addr{}, false
	}
	return a, true
}

func inPrefixes(a netip.Addr, ps []netip.Prefix) bool {
	return slices.ContainsFunc(ps, func(p netip.Prefix) bool { return p.Contains(a) })
}
