// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egresslist

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// publicIP is a public address the test resolver answers for a name it is told is public.
var publicIP = net.ParseIP("93.184.215.14")

// listHost is the name the httptest certificate carries, so TLS verifies against it.
const listHost = "example.com"

// harness is an httptest TLS list server reached through a test resolver and a test dialer, which count their
// calls and send every dial to the server whatever address was checked.
type harness struct {
	srv     *httptest.Server
	answer  []net.IP
	lookups atomic.Int32
	dials   atomic.Int32

	mu    sync.Mutex
	paths []string
}

func newHarness(t *testing.T, h http.HandlerFunc) *harness {
	t.Helper()
	hs := &harness{answer: []net.IP{publicIP}}
	hs.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hs.mu.Lock()
		hs.paths = append(hs.paths, r.URL.Path)
		hs.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(hs.srv.Close)
	return hs
}

func (hs *harness) opts() FetchOptions {
	return FetchOptions{
		Base: hs.srv.Client().Transport.(*http.Transport),
		lookup: func(context.Context, string) ([]net.IP, error) {
			hs.lookups.Add(1)
			return hs.answer, nil
		},
		dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			hs.dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, hs.srv.Listener.Addr().String())
		},
	}
}

func (hs *harness) requested(path string) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for _, p := range hs.paths {
		if p == path {
			return true
		}
	}
	return false
}

func wantClass(t *testing.T, err error, class string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Class != class {
		t.Fatalf("err = %v, want class %s", err, class)
	}
}

const listURL = "https://" + listHost + "/lists/egress.txt"

// (a) The fetch: 200 within the cap is the body, a redirect is a status failure and is not followed, cap+1 is
// too large, a stall past the timeout is a timeout.
func TestFetchHTTPSStatusCapAndTimeout(t *testing.T) {
	ok := newHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("a", MaxBodyBytes))
	})
	body, err := FetchHTTPS(context.Background(), listURL, ok.opts())
	if err != nil || len(body) != MaxBodyBytes {
		t.Fatalf("200 at the cap: len %d, err %v", len(body), err)
	}

	moved := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			_, _ = io.WriteString(w, "a.example\n")
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
	})
	_, err = FetchHTTPS(context.Background(), listURL, moved.opts())
	wantClass(t, err, ClassFetchStatus)
	if moved.requested("/elsewhere") {
		t.Error("the redirect target was requested")
	}

	big := newHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("a", MaxBodyBytes+1))
	})
	_, err = FetchHTTPS(context.Background(), listURL, big.opts())
	wantClass(t, err, ClassFetchTooLarge)

	// The stalled server answers nothing until the test ends: a handler that returned when the request's context
	// ended would send an empty 200, which can reach the client before its own deadline does.
	hold := make(chan struct{})
	stall := newHarness(t, func(http.ResponseWriter, *http.Request) { <-hold })
	t.Cleanup(func() { close(hold) }) // runs before the server's Close, which waits for this handler
	o := stall.opts()
	o.timeout = 200 * time.Millisecond
	start := time.Now()
	_, err = FetchHTTPS(context.Background(), listURL, o)
	wantClass(t, err, ClassFetchTimeout)
	if time.Since(start) > 3*time.Second {
		t.Errorf("the stalled fetch took %v, want about the timeout", time.Since(start))
	}
}

// (a) A URL with userinfo, a query, a fragment or the http scheme is refused before any lookup or dial.
func TestFetchHTTPSRefusesURLBeforeDial(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	for _, u := range []string{
		"https://user:pw@" + listHost + "/l.txt",
		"https://" + listHost + "/l.txt?ref=main",
		"https://" + listHost + "/l.txt?",
		"https://" + listHost + "/l.txt#top",
		"http://" + listHost + "/l.txt",
		"https:///l.txt",
		"https://bücher.example/l.txt",
		"https://b%C3%BCcher.example/l.txt",
	} {
		_, err := FetchHTTPS(context.Background(), u, hs.opts())
		wantClass(t, err, ClassFetchRefusedAddress)
	}
	if n := hs.lookups.Load() + hs.dials.Load(); n != 0 {
		t.Errorf("%d lookups and dials, want none", n)
	}
}

// (b) The guard: a private answer is refused, a listed internal host in liftable space is allowed, a gateway
// address is refused even when listed, and a host the boundary denies is refused with no lookup and no dial.
func TestGuardedFetchAddressRules(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })

	hs.answer = []net.IP{net.ParseIP("10.0.0.5")}
	_, err := FetchHTTPS(context.Background(), listURL, hs.opts())
	wantClass(t, err, ClassFetchRefusedAddress)
	hs.answer = []net.IP{publicIP, net.ParseIP("10.0.0.5")}
	_, err = FetchHTTPS(context.Background(), listURL, hs.opts())
	wantClass(t, err, ClassFetchRefusedAddress)
	if hs.dials.Load() != 0 {
		t.Fatalf("%d dials for a refused address, want none", hs.dials.Load())
	}
	_, err = FetchHTTPS(context.Background(), "https://10.0.0.5/l.txt", hs.opts())
	wantClass(t, err, ClassFetchRefusedAddress)

	listed := hs.opts()
	listed.InternalHosts = []types.InternalHost{{HostSuffix: listHost}}
	hs.answer = []net.IP{net.ParseIP("10.0.0.5")}
	if body, err := FetchHTTPS(context.Background(), listURL, listed); err != nil || string(body) != "a.example\n" {
		t.Fatalf("listed internal host: %q, %v", body, err)
	}
	scoped := hs.opts()
	scoped.InternalHosts = []types.InternalHost{{HostSuffix: listHost, CIDRs: []string{"10.9.0.0/16"}}}
	_, err = FetchHTTPS(context.Background(), listURL, scoped)
	wantClass(t, err, ClassFetchRefusedAddress)
	hs.answer = []net.IP{net.ParseIP("192.0.2.7")} // TEST-NET-1: private space outside Liftable
	_, err = FetchHTTPS(context.Background(), listURL, listed)
	wantClass(t, err, ClassFetchRefusedAddress)

	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "::1", "fd00:ec2::254", "168.63.129.16"} {
		hs.answer = []net.IP{net.ParseIP(ip)}
		dials := hs.dials.Load()
		_, err = FetchHTTPS(context.Background(), listURL, listed)
		wantClass(t, err, ClassFetchRefusedAddress)
		if hs.dials.Load() != dials {
			t.Errorf("%s was dialled", ip)
		}
	}

	hs.answer = []net.IP{publicIP}
	lookups, dials := hs.lookups.Load(), hs.dials.Load()
	for _, deny := range [][]string{{listHost}, {"*." + "com"}, {listHost + ":443"}} {
		o := hs.opts()
		o.DeniedDomains = deny
		_, err = FetchHTTPS(context.Background(), listURL, o)
		wantClass(t, err, ClassFetchDeniedHost)
	}
	if hs.lookups.Load() != lookups || hs.dials.Load() != dials {
		t.Errorf("a denied host was looked up or dialled")
	}
	o := hs.opts()
	o.DeniedDomains = []string{"other.example", listHost + ":8443"}
	if _, err := FetchHTTPS(context.Background(), listURL, o); err != nil {
		t.Errorf("a host the denies do not name: %v", err)
	}
}

// connectProxy is a forward proxy that counts CONNECTs and tunnels each one to the list server.
func connectProxy(t *testing.T, target string, connects *atomic.Int32) *url.URL {
	t.Helper()
	return connectProxyWith(t, target, func(string) bool { connects.Add(1); return true })
}

// connectProxyWith is a forward proxy that hands each CONNECT's target to onConnect and tunnels it to the list
// server when onConnect returns true. Otherwise it answers 403.
func connectProxyWith(t *testing.T, target string, onConnect func(connectTarget string) bool) *url.URL {
	t.Helper()
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !onConnect(r.Host) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", target)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
		_ = rw.Flush()
		go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(p.Close)
	u, _ := url.Parse(p.URL)
	return u
}

// (c) With a proxy on the base transport, a forbidden target fails before the proxy hears of it, and an allowed
// one goes through the proxy, not a direct dial.
func TestGuardedFetchThroughProxy(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	var connects atomic.Int32
	pu := connectProxy(t, hs.srv.Listener.Addr().String(), &connects)
	o := hs.opts()
	base := o.Base.Clone()
	base.Proxy = http.ProxyURL(pu)
	o.Base = base

	hs.answer = []net.IP{net.ParseIP("10.0.0.5")}
	_, err := FetchHTTPS(context.Background(), listURL, o)
	wantClass(t, err, ClassFetchRefusedAddress)
	_, err = FetchHTTPS(context.Background(), "https://169.254.169.254/l.txt", o)
	wantClass(t, err, ClassFetchRefusedAddress)
	denied := o
	denied.DeniedDomains = []string{listHost}
	_, err = FetchHTTPS(context.Background(), listURL, denied)
	wantClass(t, err, ClassFetchDeniedHost)
	if connects.Load() != 0 {
		t.Fatalf("the proxy saw %d CONNECTs for forbidden targets", connects.Load())
	}

	hs.answer = []net.IP{publicIP}
	body, err := FetchHTTPS(context.Background(), listURL, o)
	if err != nil || string(body) != "a.example\n" {
		t.Fatalf("through the proxy: %q, %v", body, err)
	}
	if connects.Load() != 1 || hs.dials.Load() != 0 {
		t.Errorf("connects %d, direct dials %d; want 1 and 0", connects.Load(), hs.dials.Load())
	}
}

// (c2) Through a proxy, a name this machine cannot resolve is refused, and so is a name with any refused address
// among its answers. The proxy hears of neither.
func TestGuardedFetchThroughProxyChecksEveryAddress(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	var connects atomic.Int32
	pu := connectProxy(t, hs.srv.Listener.Addr().String(), &connects)
	o := hs.opts()
	base := o.Base.Clone()
	base.Proxy = http.ProxyURL(pu)
	o.Base = base

	failing := o
	failing.lookup = func(context.Context, string) ([]net.IP, error) { return nil, errors.New("no such host") }
	_, err := FetchHTTPS(context.Background(), listURL, failing)
	wantClass(t, err, ClassFetchFailed)
	hs.answer = nil
	_, err = FetchHTTPS(context.Background(), listURL, o)
	wantClass(t, err, ClassFetchFailed)
	for _, bad := range []string{"10.0.0.5", "169.254.169.254"} {
		hs.answer = []net.IP{publicIP, net.ParseIP(bad)}
		_, err = FetchHTTPS(context.Background(), listURL, o)
		wantClass(t, err, ClassFetchRefusedAddress)
	}
	if connects.Load() != 0 || hs.dials.Load() != 0 {
		t.Fatalf("connects %d, direct dials %d for refused targets; want 0 and 0", connects.Load(), hs.dials.Load())
	}
}

// (c2b) Through a proxy, the CONNECT names the address the guard checked, never the name, and TLS still verifies
// the name: the test certificate carries the name, not the address. A proxy that refuses CONNECT to an address
// fails the fetch as fetch_proxy_refused, with no direct dial.
func TestGuardedFetchThroughProxyConnectsToCheckedAddress(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	var mu sync.Mutex
	var targets []string
	refuse := false
	pu := connectProxyWith(t, hs.srv.Listener.Addr().String(), func(target string) bool {
		mu.Lock()
		defer mu.Unlock()
		targets = append(targets, target)
		return !refuse
	})
	o := hs.opts()
	base := o.Base.Clone()
	base.Proxy = http.ProxyURL(pu)
	o.Base = base

	body, err := FetchHTTPS(context.Background(), listURL, o)
	if err != nil || string(body) != "a.example\n" {
		t.Fatalf("through the proxy: %q, %v", body, err)
	}
	want := net.JoinHostPort(publicIP.String(), "443")
	mu.Lock()
	got := append([]string(nil), targets...)
	refuse, targets = true, nil
	mu.Unlock()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("CONNECT targets %q; want only the checked address %q", got, want)
	}

	_, err = FetchHTTPS(context.Background(), listURL, o)
	wantClass(t, err, ClassFetchProxyRefused)
	mu.Lock()
	defer mu.Unlock()
	if len(targets) != 1 || targets[0] != want || hs.dials.Load() != 0 {
		t.Errorf("refused: CONNECT targets %q, direct dials %d; want only %q and 0", targets, hs.dials.Load(), want)
	}
}

// (c3) CheckHost refuses a host the boundary denies, in any case and with a trailing dot, and passes any other.
func TestCheckHost(t *testing.T) {
	ctx := context.Background()
	denied := FetchOptions{DeniedDomains: []string{"api.github.com"}}
	wantClass(t, CheckHost(ctx, "api.github.com", 443, denied), ClassFetchDeniedHost)
	wantClass(t, CheckHost(ctx, "API.GitHub.com.", 443, denied), ClassFetchDeniedHost)
	if err := CheckHost(ctx, "api.github.com", 443, FetchOptions{DeniedDomains: []string{"other.example"}}); err != nil {
		t.Fatalf("an allowed host = %v", err)
	}
	if err := CheckHost(ctx, "api.github.com", 443, FetchOptions{}); err != nil {
		t.Fatalf("no denied domains = %v", err)
	}
}

// (d) No failure's text carries the URL, the body, the status text or a token.
func TestFetchErrorsCarryNoUpstreamText(t *testing.T) {
	const marker = "MARKER-7f3a"
	hold := make(chan struct{}) // the stall answers nothing until the test ends, as in the timeout test
	hs := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big-" + marker:
			_, _ = io.WriteString(w, marker+strings.Repeat("a", MaxBodyBytes))
		case "/stall-" + marker:
			<-hold
		default:
			w.Header().Set("X-Note", marker)
			http.Error(w, marker+" refused", http.StatusForbidden)
		}
	})
	t.Cleanup(func() { close(hold) })
	stall := hs.opts()
	stall.timeout = 200 * time.Millisecond
	untrusted := hs.opts()
	untrusted.Base = &http.Transport{}
	denied := hs.opts()
	denied.DeniedDomains = []string{listHost}
	private := hs.opts()
	cases := []struct {
		url  string
		opts FetchOptions
		pre  func()
	}{
		{"https://" + listHost + "/status-" + marker, hs.opts(), nil},
		{"https://" + listHost + "/big-" + marker, hs.opts(), nil},
		{"https://" + listHost + "/stall-" + marker, stall, nil},
		{"https://" + listHost + "/tls-" + marker, untrusted, nil},
		{"https://" + listHost + "/denied-" + marker, denied, nil},
		{"https://ghp_" + marker + "@" + listHost + "/l.txt", hs.opts(), nil},
		{"https://" + listHost + "/l.txt?token=" + marker, hs.opts(), nil},
		{"https://" + listHost + "/private-" + marker, private, func() { hs.answer = []net.IP{net.ParseIP("10.1.2.3")} }},
	}
	classes := map[string]bool{}
	for _, c := range cases {
		if c.pre != nil {
			c.pre()
		}
		_, err := FetchHTTPS(context.Background(), c.url, c.opts)
		if err == nil {
			t.Fatalf("%s: no error", c.url)
		}
		msg := err.Error()
		for _, bad := range []string{marker, listHost, "Forbidden", "403", "https", "ghp_"} {
			if strings.Contains(msg, bad) {
				t.Errorf("error %q carries %q", msg, bad)
			}
		}
		classes[ClassOf(err)] = true
	}
	for _, want := range []string{ClassFetchStatus, ClassFetchTooLarge, ClassFetchTimeout, ClassFetchTLS, ClassFetchDeniedHost, ClassFetchRefusedAddress} {
		if !classes[want] {
			t.Errorf("no case gave %s; got %v", want, classes)
		}
	}
}

func TestErrorText(t *testing.T) {
	if got := (&Error{Class: ClassParseInvalid, Line: 7}).Error(); got != "parse_invalid (line 7)" {
		t.Errorf("parse error = %q", got)
	}
	if got := (&Error{Class: ClassTooManyEntries, Line: 1025, Limit: 1024}).Error(); got != "too_many_entries (limit 1024, line 1025)" {
		t.Errorf("entry cap error = %q", got)
	}
	if got := (&Error{Class: ClassEmptyList}).Error(); got != "empty_list" {
		t.Errorf("empty list error = %q", got)
	}
	if got := ClassOf(errors.New("anything")); got != ClassFetchFailed {
		t.Errorf("ClassOf(plain) = %q", got)
	}
}

// A Unicode spelling of a denied punycode host is refused before the deny check could miss it, by the fetch and
// by the transport another reader builds on.
func TestGuardedFetchRefusesNonASCIIHost(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	o := hs.opts()
	o.DeniedDomains = []string{"xn--bcher-kva.example"}
	for _, u := range []string{"https://bücher.example/l.txt", "https://b%C3%BCcher.example/l.txt"} {
		if _, err := ValidateURL(u); err == nil {
			t.Errorf("ValidateURL(%q) accepted a non-ASCII host", u)
		}
	}
	_, err := FetchHTTPS(context.Background(), "https://bücher.example/l.txt", o)
	wantClass(t, err, ClassFetchRefusedAddress)
	_, err = FetchHTTPS(context.Background(), "https://xn--bcher-kva.example/l.txt", o)
	wantClass(t, err, ClassFetchDeniedHost)
	req, _ := http.NewRequest(http.MethodGet, "https://bücher.example/l.txt", nil)
	_, err = GuardedTransport(o.Base, o).RoundTrip(req)
	wantClass(t, err, ClassFetchRefusedAddress)
	if hs.lookups.Load()+hs.dials.Load() != 0 {
		t.Errorf("a refused host was looked up or dialled")
	}
}

// Classify keeps a guard's class, and names a deadline and a certificate failure, so a reader that builds on
// GuardedTransport answers with a class and never the transport's error.
func TestClassify(t *testing.T) {
	hs := newHarness(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a.example\n") })
	o := hs.opts()
	o.Base = &http.Transport{}
	client := &http.Client{Transport: GuardedTransport(o.Base, o)}
	_, err := client.Get(listURL)
	if got := Classify(err); got.Class != ClassFetchTLS || strings.Contains(got.Error(), listHost) {
		t.Errorf("untrusted certificate = %v (from %v), want fetch_tls", got, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	_, err = (&http.Client{Transport: GuardedTransport(hs.opts().Base, hs.opts())}).Do(req)
	wantClass(t, Classify(err), ClassFetchTimeout)
	wantClass(t, Classify(&Error{Class: ClassFetchDeniedHost}), ClassFetchDeniedHost)
	wantClass(t, Classify(errors.New("x")), ClassFetchFailed)
}
