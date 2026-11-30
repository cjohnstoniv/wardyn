// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egresslist

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/ipguard"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// FetchTimeout bounds one fetch, the body read included.
	FetchTimeout = 10 * time.Second
	// MaxBodyBytes bounds a fetched list. One byte more is fetch_too_large.
	MaxBodyBytes = 256 << 10
)

// FetchOptions are the control plane's own egress rules for one fetch.
type FetchOptions struct {
	// Base is the transport FetchHTTPS clones. Nil is http.DefaultTransport, which carries the daemon proxy.
	Base *http.Transport
	// InternalHosts is the site config's internal hosts. Only a listed host may sit in private space, and only in
	// the part an operator may lift.
	InternalHosts []types.InternalHost
	// DeniedDomains is the boundary's denied_domains. A host they deny is never contacted.
	DeniedDomains []string

	// Test seams: the resolver, the direct dial and the timeout. Nil or zero is the real one.
	lookup  func(ctx context.Context, host string) ([]net.IP, error)
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	timeout time.Duration
}

// ValidateURL accepts an https URL with a host and no userinfo, query or fragment. The port is optional.
func ValidateURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(rawURL, "?#") ||
		!asciiHost(u.Hostname()) {
		return nil, failure(ClassFetchRefusedAddress)
	}
	return u, nil
}

// asciiHost reports whether host is spelled in ASCII alone. The deny check reads the name as written while the
// dial uses its punycode form, so a Unicode spelling of a denied xn-- name is refused rather than compared.
func asciiHost(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return false
		}
	}
	return host != ""
}

// FetchHTTPS fetches one list: status 200 only, no redirect, at most MaxBodyBytes, within FetchTimeout, through
// GuardedTransport over opts.Base.
func FetchHTTPS(ctx context.Context, rawURL string, opts FetchOptions) ([]byte, error) {
	u, err := ValidateURL(rawURL)
	if err != nil {
		return nil, err
	}
	base := opts.Base
	if base == nil {
		dt, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, failure(ClassFetchFailed)
		}
		base = dt
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(opts.timeout, FetchTimeout))
	defer cancel()
	client := &http.Client{
		Transport:     GuardedTransport(base, opts),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, failure(ClassFetchRefusedAddress)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, Classify(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, failure(ClassFetchStatus)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, Classify(err)
	}
	if len(body) > MaxBodyBytes {
		return nil, failure(ClassFetchTooLarge)
	}
	return body, nil
}

// Classify turns a transport or read error into its class: a guard refusal keeps its own, a deadline is
// fetch_timeout, a certificate or handshake failure is fetch_tls, and anything else is fetch_failed. A caller
// returns what Classify gives and drops err, which can quote the URL.
func Classify(err error) *Error {
	var own *Error
	var netErr net.Error
	var certErr *tls.CertificateVerificationError
	var authErr x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	switch {
	case errors.As(err, &own):
		return own
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return failure(ClassFetchTimeout)
	case errors.As(err, &certErr), errors.As(err, &authErr), errors.As(err, &hostErr), errors.As(err, &invalidErr),
		errors.As(err, &recordErr), errors.As(err, &alertErr):
		return failure(ClassFetchTLS)
	}
	return failure(ClassFetchFailed)
}

var (
	// v4Compatible (::/96) and sixToFour (2002::/16) embed an IPv4 the shared guards judge only in part. No list
	// host needs them, so the fetch refuses both, as the portal fetch does.
	v4Compatible = netip.MustParsePrefix("::/96")
	sixToFour    = netip.MustParsePrefix("2002::/16")
)

// internalRule is one compiled internal host: a label suffix and the ranges it lifts (none is all of Liftable).
type internalRule struct {
	suffix string
	cidrs  []netip.Prefix
}

// guard decides which targets a list fetch may contact.
type guard struct {
	internal []internalRule
	denies   egress.Evaluator // nil when the boundary denies nothing
	lookup   func(ctx context.Context, host string) ([]net.IP, error)
}

func newGuard(opts FetchOptions) *guard {
	g := &guard{lookup: opts.lookup}
	if g.lookup == nil {
		g.lookup = func(ctx context.Context, host string) ([]net.IP, error) {
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			ips := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
			return ips, err
		}
	}
	if len(opts.DeniedDomains) > 0 {
		g.denies = proxy.NewBuiltinEvaluator(types.RunPolicySpec{DeniedDomains: opts.DeniedDomains})
	}
next:
	for _, h := range opts.InternalHosts {
		r := internalRule{suffix: canonHost(h.HostSuffix)}
		if r.suffix == "" {
			continue
		}
		for _, c := range h.CIDRs {
			p, err := netip.ParsePrefix(strings.TrimSpace(c))
			if err != nil {
				continue next // an entry whose ranges cannot all be read lifts nothing
			}
			r.cidrs = append(r.cidrs, p.Masked())
		}
		g.internal = append(g.internal, r)
	}
	return g
}

func canonHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(h), "[]")), ".")
}

// The list fetch keeps its own address predicate because ipguard holds membership only, by design.
func (g *guard) addressRefused(host string, ip net.IP) bool {
	if ip == nil || ipguard.GatewayIPRefused(ip) {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	if addr = addr.Unmap(); v4Compatible.Contains(addr) || sixToFour.Contains(addr) {
		return true
	}
	if private, _ := ipguard.PrivateReserved(ip); private {
		return !ipguard.InLiftable(ip) || !g.lifts(host, addr)
	}
	return false
}

// lifts reports whether an internal host entry names host and, when it has ranges, covers addr.
func (g *guard) lifts(host string, addr netip.Addr) bool {
	for _, r := range g.internal {
		if host != r.suffix && !strings.HasSuffix(host, "."+r.suffix) {
			continue
		}
		if len(r.cidrs) == 0 {
			return true
		}
		for _, p := range r.cidrs {
			if p.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// denied reports whether the boundary's denied_domains deny host on port, by the proxy's own matching.
func (g *guard) denied(ctx context.Context, host string, port int) bool {
	if g.denies == nil {
		return false
	}
	v, err := g.denies.EvaluateHost(ctx, egress.Request{Host: host, Port: port, Method: http.MethodConnect})
	return err != nil || v == egress.VerdictDeny
}

// resolve returns the addresses host may be dialled at, refusing the host when any answer is refused. A name
// this machine cannot resolve is a failure, through the daemon proxy too.
func (g *guard) resolve(ctx context.Context, host string) ([]net.IP, error) {
	host = canonHost(host)
	if ip := net.ParseIP(host); ip != nil {
		if g.addressRefused(host, ip) {
			return nil, failure(ClassFetchRefusedAddress)
		}
		return []net.IP{ip}, nil
	}
	ips, err := g.lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		if ctx.Err() != nil {
			return nil, Classify(ctx.Err())
		}
		return nil, failure(ClassFetchFailed)
	}
	for _, ip := range ips {
		if g.addressRefused(host, ip) {
			return nil, failure(ClassFetchRefusedAddress)
		}
	}
	return ips, nil
}

// CheckHost refuses host on port as GuardedTransport does before any lookup: fetch_denied_host when the boundary's
// denied domains deny it. It is for a read whose client is built elsewhere, such as the GitHub App's.
func CheckHost(ctx context.Context, host string, port int, opts FetchOptions) error {
	if !asciiHost(host) {
		return failure(ClassFetchRefusedAddress)
	}
	if newGuard(opts).denied(ctx, canonHost(host), port) {
		return failure(ClassFetchDeniedHost)
	}
	return nil
}

// GuardedTransport clones base and puts the list fetch's rules in front of it, on the model of the image
// admitter's guarded transport:
//   - every request must be https, and a host the boundary denies fails before any lookup or dial;
//   - the proxy is chosen once per request, the target is checked before the proxy is told about it, and the
//     proxy is asked to CONNECT to a checked address, with TLS verified against the name;
//   - a direct dial resolves the host, refuses it when any answer is refused, and connects to a checked address,
//     which the dialer's Control checks again.
func GuardedTransport(base *http.Transport, opts FetchOptions) http.RoundTripper {
	g := newGuard(opts)
	tr := base.Clone()
	baseProxy := tr.Proxy
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		pu, _ := req.Context().Value(proxyChoiceKey{}).(*url.URL)
		return pu, nil
	}
	tr.DialTLSContext = nil
	//lint:ignore SA1019 a base's own dial hooks, the deprecated ones too, would skip the guard
	tr.DialTLS, tr.Dial = nil, nil
	plain := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if pu, _ := ctx.Value(proxyChoiceKey{}).(*url.URL); pu != nil && addr == proxyHostPort(pu) {
			return plain.DialContext(ctx, network, addr)
		}
		h, p, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, failure(ClassFetchRefusedAddress)
		}
		ips, err := g.resolve(ctx, h)
		if err != nil {
			return nil, err
		}
		dial := opts.dial
		if dial == nil {
			host := canonHost(h)
			dial = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second,
				Control: func(_, address string, _ syscall.RawConn) error {
					ah, _, err := net.SplitHostPort(address)
					if err != nil || g.addressRefused(host, net.ParseIP(ah)) {
						return failure(ClassFetchRefusedAddress)
					}
					return nil
				}}).DialContext
		}
		var last error
		for _, ip := range ips {
			c, err := dial(ctx, network, net.JoinHostPort(ip.String(), p))
			if err == nil {
				return c, nil
			}
			last = err
		}
		return nil, last
	}
	return &guardedRT{tr: tr, baseProxy: baseProxy, g: g}
}

// proxyChoiceKey carries the proxy chosen for one request to the transport's Proxy and DialContext hooks.
type proxyChoiceKey struct{}

type guardedRT struct {
	tr        *http.Transport
	baseProxy func(*http.Request) (*url.URL, error)
	g         *guard
}

func (rt *guardedRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || !asciiHost(req.URL.Hostname()) {
		return nil, failure(ClassFetchRefusedAddress)
	}
	port := 443
	if ps := req.URL.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil {
			return nil, failure(ClassFetchRefusedAddress)
		}
		port = n
	}
	if rt.g.denied(req.Context(), canonHost(req.URL.Hostname()), port) {
		return nil, failure(ClassFetchDeniedHost)
	}
	if rt.baseProxy == nil {
		return rt.tr.RoundTrip(req)
	}
	pu, err := rt.baseProxy(req)
	if err != nil {
		return nil, failure(ClassFetchFailed)
	}
	if pu == nil {
		return rt.tr.RoundTrip(req)
	}
	// The guard checks every address the name resolves to and refuses the fetch when the name does not resolve or
	// any address is refused. The proxy is then asked to CONNECT to a checked address, never to the name, so it
	// cannot resolve the name again and reach an address the guard never saw. TLS still verifies the name and
	// sends it as SNI, and the Host header keeps it. The trade-off: a proxy that refuses CONNECT to an IP address
	// fails the fetch as fetch_proxy_refused rather than falling back to the name.
	host := req.URL.Hostname()
	ips, err := rt.g.resolve(req.Context(), host)
	if err != nil {
		return nil, err
	}
	tr := rt.tr.Clone()
	tr.DisableKeepAlives = true // this clone serves one request; it keeps no idle connection
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	// TLSClientConfig serves the origin hop inside the tunnel, so it carries the list name: the dial address is
	// the checked IP, and an empty ServerName would verify that. Go's transport also uses TLSClientConfig for an
	// https proxy's own handshake unless DialTLSContext is set, and DialTLSContext is used only for that first
	// hop when a proxy is in play. So an https proxy gets its own handshake here, verified against its own name.
	proxyTLS := tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = host
	if pu.Scheme == "https" {
		proxyTLS.ServerName, proxyTLS.NextProtos = pu.Hostname(), nil // CONNECT is HTTP/1.1
		dial := tr.DialContext
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if d := tr.TLSHandshakeTimeout; d > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, d)
				defer cancel()
			}
			tc := tls.Client(c, proxyTLS)
			if err := tc.HandshakeContext(ctx); err != nil {
				_ = c.Close()
				return nil, err
			}
			return tc, nil
		}
	}
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
		if res.StatusCode != http.StatusOK {
			return failure(ClassFetchProxyRefused)
		}
		return nil
	}
	ctx := context.WithValue(req.Context(), proxyChoiceKey{}, pu)
	var last error
	for _, ip := range ips {
		out := req.Clone(ctx)
		out.URL.Host = net.JoinHostPort(ip.String(), strconv.Itoa(port))
		out.Host = cmp.Or(req.Host, req.URL.Host)
		resp, err := tr.RoundTrip(out)
		if err == nil {
			resp.Request = req
			return resp, nil
		}
		if last = err; ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

// CloseIdleConnections lets a client built on this transport drop its idle connections.
func (rt *guardedRT) CloseIdleConnections() { rt.tr.CloseIdleConnections() }

func proxyHostPort(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := map[string]string{"https": "443", "socks5": "1080", "socks5h": "1080"}[u.Scheme]
	if port == "" {
		port = "80"
	}
	return net.JoinHostPort(u.Hostname(), port)
}
