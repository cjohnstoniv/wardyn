// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

func TestRunnerRelayListenerBindsOnlyTheGateway(t *testing.T) {
	gw := netip.MustParseAddr("172.17.0.1")
	bridge := []netip.Addr{gw}
	for _, tc := range []struct {
		name   string
		addr   netip.Addr
		bridge []netip.Addr
		ok     bool
	}{
		{"the bridge's host-gateway", gw, bridge, true},
		{"every IPv4 interface", netip.MustParseAddr("0.0.0.0"), append(bridge, netip.MustParseAddr("0.0.0.0")), false},
		{"every IPv6 interface", netip.MustParseAddr("::"), append(bridge, netip.MustParseAddr("::")), false},
		{"loopback", netip.MustParseAddr("127.0.0.1"), append(bridge, netip.MustParseAddr("127.0.0.1")), false},
		{"another interface's address", netip.MustParseAddr("192.168.1.20"), bridge, false},
		{"no gateway reported", netip.Addr{}, bridge, false},
	} {
		if err := relayBind(tc.addr, tc.bridge); (err == nil) != tc.ok {
			t.Errorf("%s: relayBind(%s) = %v, want ok=%v", tc.name, tc.addr, err, tc.ok)
		}
	}
}

var (
	testGateway = netip.MustParseAddr("172.17.0.1")
	testNative  = dockerEngine{desc: `"Ubuntu 24.04 LTS" (laptop)`, native: true, gateway: testGateway, bridge: []netip.Addr{testGateway}}
	testVM      = dockerEngine{desc: `"Alpine Linux v3.21" (lima-rancher-desktop)`, why: "its bridge interface is not on this host"}
	testVeth    = netip.MustParseAddr("192.168.143.2")
)

func pair(bind, target string) relayPair { return relayPair{netip.MustParseAddr(bind), target} }

// The search list: native has one pair, a VM-backed engine the known routes in order, the veth pair
// only where this host holds veth-rd-wsl; explicit values narrow it and are never replaced.
func TestRelayCandidates(t *testing.T) {
	vmVeth := testVM
	vmVeth.veth = []netip.Addr{testVeth}
	vm := []relayPair{pair("127.0.0.1", "host-gateway"), pair("127.0.0.1", "192.168.5.2"), pair("127.0.0.1", "192.168.127.254")}
	for _, tc := range []struct {
		name string
		eng  dockerEngine
		want relayPair
		out  []relayPair
	}{
		{"native", testNative, relayPair{}, []relayPair{pair("172.17.0.1", "host-gateway")}},
		{"VM-backed", testVM, relayPair{}, vm},
		{"VM-backed with veth-rd-wsl", vmVeth, relayPair{}, []relayPair{vm[0], pair("192.168.143.2", "192.168.143.2"), vm[1], vm[2]}},
		{"an explicit bind filters", vmVeth, relayPair{bind: relayLoopback}, vm},
		{"an explicit target filters", testVM, relayPair{target: "192.168.5.2"}, vm[1:2]},
		{"an unmatched explicit target is kept", testVM, relayPair{target: "192.0.2.1"}, []relayPair{pair("127.0.0.1", "192.0.2.1")}},
		{"an unmatched explicit pair is exactly that pair", testVM, pair("192.168.143.2", "192.0.2.1"), []relayPair{pair("192.168.143.2", "192.0.2.1")}},
		// Both flags must match: loopback alone matches three pairs, the target none.
		{"both flags, only that pair", testVM, pair("127.0.0.1", "10.0.0.5"), []relayPair{pair("127.0.0.1", "10.0.0.5")}},
		{"both flags matching one candidate", vmVeth, pair("127.0.0.1", "192.168.5.2"), vm[1:2]},
		{"native with loopback", testNative, relayPair{bind: relayLoopback}, []relayPair{pair("127.0.0.1", "host-gateway")}},
	} {
		if got := relayCandidates(tc.eng, tc.want); !slices.Equal(got, tc.out) {
			t.Errorf("%s: relayCandidates = %v, want %v", tc.name, got, tc.out)
		}
	}
}

// The relay's bind is a security rule, the same on every engine: loopback, a veth-rd-wsl address or a
// native bridge's gateway, never an address another computer reaches.
func TestAdmitRelayBind(t *testing.T) {
	vmVeth := testVM
	vmVeth.veth = []netip.Addr{testVeth}
	noBridge := testNative
	noBridge.bridge = nil
	for _, tc := range []struct {
		name string
		addr string
		eng  dockerEngine
		ok   bool
	}{
		{"every IPv4 interface, native", "0.0.0.0", testNative, false},
		{"every IPv4 interface, VM-backed", "0.0.0.0", testVM, false},
		{"every IPv6 interface, native", "::", testNative, false},
		{"every IPv6 interface, VM-backed", "::", testVM, false},
		{"multicast, native", "224.0.0.1", testNative, false},
		{"multicast, VM-backed", "ff02::1", testVM, false},
		{"loopback, native", "127.0.0.1", testNative, true},
		{"loopback, VM-backed", "127.0.0.1", testVM, true},
		{"IPv6 loopback, VM-backed", "::1", testVM, true},
		{"the native gateway its bridge holds", "172.17.0.1", testNative, true},
		{"the native gateway its bridge does not hold", "172.17.0.1", noBridge, false},
		{"a LAN address, native", "192.168.1.20", testNative, false},
		{"a LAN address, VM-backed", "192.168.1.20", testVM, false},
		{"a held veth-rd-wsl address", "192.168.143.2", vmVeth, true},
		{"a veth-rd-wsl address this host does not hold", "192.168.143.2", testVM, false},
		{"the gateway on a VM-backed engine", "172.17.0.1", dockerEngine{gateway: testGateway, bridge: []netip.Addr{testGateway}}, false},
	} {
		if err := admitRelayBind(netip.MustParseAddr(tc.addr), tc.eng); (err == nil) != tc.ok {
			t.Errorf("%s: admitRelayBind(%s) = %v, want ok=%v", tc.name, tc.addr, err, tc.ok)
		}
	}
}

// A listener a container reaches only after a moment (Docker Desktop on WSL2) is retried on the same
// pair, not skipped for the next.
func TestFindRelayRetriesAPairBeforeMovingOn(t *testing.T) {
	quickAttempts(t)
	calls := 0
	reachesOnTheThird := func(ctx context.Context, target string, port uint16) error {
		calls++
		if calls < 3 {
			return errors.New("did not connect")
		}
		return dialProbe(target)(ctx, target, port)
	}
	if got, err := findRelay(context.Background(), reachesOnTheThird, testVM, relayPair{}); err != nil || got != pair("127.0.0.1", "host-gateway") || calls != 3 {
		t.Fatalf("findRelay = %v, %v after %d probes; want the first pair on the third", got, err, calls)
	}
}

// Until serve has found where a proxy reaches it, the relay listens nowhere; then it listens on the
// pair's bind and hands the driver the pair's target.
func TestRelayEnsureNeedsAPair(t *testing.T) {
	r := &localRelay{ctx: context.Background(), listeners: map[uint16]net.Listener{}, conns: map[net.Conn]*runnerwire.Peer{}}
	defer r.Close()
	u := &url.URL{Scheme: "https", Host: "wardynd.internal:1"}
	if _, err := r.Ensure(u); err == nil {
		t.Fatal("Ensure listened before any pair was set")
	}
	r.use(pair("127.0.0.1", "192.168.5.2"))
	// Ensure listens on the URL's own port, never port 0, so the test picks a free port, and picks again when
	// another process took it before the bind.
	var target string
	var err error
	for range 20 {
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			t.Fatal(lerr)
		}
		u.Host = ln.Addr().String()
		_ = ln.Close()
		if target, err = r.Ensure(u); err == nil {
			break
		}
	}
	if err != nil || target != "192.168.5.2" {
		t.Fatalf("Ensure = %q, %v; want the pair's target", target, err)
	}
}

// A restarted runner holds no listener until a run starts, so the proxies from before it could not renew: reopen
// listens again at each port they dial, and says so when it cannot.
func TestRelayReopensForRunningProxies(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := strconv.Itoa(held.Addr().(*net.TCPAddr).Port)
	urls := []*url.URL{{Scheme: "https", Host: "wardynd.internal:" + port}, {Scheme: "https", Host: "wardynd.internal:" + port}}
	relayAt := func(bind string) *localRelay {
		r := &localRelay{ctx: context.Background(), listeners: map[uint16]net.Listener{}, conns: map[net.Conn]*runnerwire.Peer{}}
		r.use(pair(bind, "host-gateway"))
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	if err := relayAt("127.0.0.1").reopen(urls); err == nil || !strings.Contains(err.Error(), "cannot reach the organisation") {
		t.Fatalf("reopen on a port another program holds = %v; want it named", err)
	}
	// The same port on another loopback address, so the test names a port nothing else took.
	if err := relayAt("127.0.0.2").reopen(urls); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", "127.0.0.2:"+port)
	if err != nil {
		t.Fatalf("nothing listens for the running proxy: %v", err)
	}
	_ = c.Close()
}

// dialProbe is a probe container that reaches this host's loopback only through the targets listed.
func dialProbe(reach ...string) relayProbe {
	return func(_ context.Context, target string, port uint16) error {
		if !slices.Contains(reach, target) {
			return errors.New("did not connect")
		}
		c, err := net.Dial("tcp", netip.AddrPortFrom(relayLoopback, port).String())
		if err != nil {
			return err
		}
		return c.Close()
	}
}

// quickAttempts runs relayAttempts' three probes back to back.
func quickAttempts(t *testing.T) {
	old := relayAttempts
	relayAttempts = []time.Duration{0, 0, 0}
	t.Cleanup(func() { relayAttempts = old })
}

// A pair passes only when the probe passes and the runner's own listener accepted its connection.
func TestFindRelayRequiresTheListenerToAccept(t *testing.T) {
	quickAttempts(t)
	ctx := context.Background()
	answeredElsewhere := func(context.Context, string, uint16) error { return nil } // exit 0, nothing dialled here
	if _, err := findRelay(ctx, answeredElsewhere, testVM, relayPair{target: "192.168.5.2"}); err == nil || !strings.Contains(err.Error(), "not to this runner's listener") {
		t.Fatalf("a probe that never reached the listener passed: %v", err)
	}
	if got, err := findRelay(ctx, dialProbe("host-gateway"), testVM, relayPair{}); err != nil || got != pair("127.0.0.1", "host-gateway") {
		t.Fatalf("findRelay = %v, %v; want the first pair", got, err)
	}
	if got, err := findRelay(ctx, dialProbe("192.168.5.2"), testVM, relayPair{}); err != nil || got != pair("127.0.0.1", "192.168.5.2") {
		t.Fatalf("findRelay = %v, %v; want the first pair that passes", got, err)
	}
	_, err := findRelay(ctx, dialProbe(), testVM, relayPair{})
	for _, want := range []string{`"Alpine Linux v3.21" (lima-rancher-desktop)`, "listen 127.0.0.1, reach at host-gateway: did not connect",
		"reach at 192.168.5.2", "reach at 192.168.127.254", "3 attempts", "--relay-listen", "WARDYN_RELAY_LISTEN", "--relay-host-target", "WARDYN_RELAY_HOST_TARGET"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no pair passed, and the refusal lacks %q: %v", want, err)
		}
	}
	if _, err := findRelay(ctx, dialProbe("host-gateway"), testNative, relayPair{bind: netip.MustParseAddr("0.0.0.0")}); err == nil || !strings.Contains(err.Error(), "refusing to listen on 0.0.0.0") {
		t.Fatalf("an unspecified bind was probed: %v", err)
	}
}

// TestRunnerRelayForwardsOverItsOwnStream drives localRelay's copy loop on a
// loopback listener (relayBind is bypassed: no Docker bridge here): bytes go
// both ways over one relay stream with no target, and the connection closes
// when its session goes offline.
func TestRunnerRelayForwardsOverItsOwnStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opened := make(chan *runnerwire.Stream, 1)
	orgConn, runConn := runnerwire.Loopback()
	org := runnerwire.NewPeer(orgConn, runnerwire.PeerConfig{Org: true, OnOpen: func(s *runnerwire.Stream, o runnerwire.Open) error {
		if o.Kind != runnerwire.KindRelay || o.Target != "" {
			t.Errorf("runner opened %+v", o)
		}
		opened <- s
		return nil
	}})
	run := runnerwire.NewPeer(runConn, runnerwire.PeerConfig{})
	go func() { _ = org.Run(ctx) }()
	go func() { _ = run.Run(ctx) }()

	r := &localRelay{ctx: ctx, pair: pair("127.0.0.1", "host-gateway"), listeners: map[uint16]net.Listener{}, conns: map[net.Conn]*runnerwire.Peer{}}
	defer r.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.listeners[1] = ln
	go r.serve(ln)

	offline, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := offline.Read(make([]byte, 1)); n != 0 {
		t.Fatal("an offline relay carried bytes")
	}

	r.Online(run)
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello org")); err != nil {
		t.Fatal(err)
	}
	st := <-opened
	buf := make([]byte, 9)
	if _, err := io.ReadFull(st, buf); err != nil || string(buf) != "hello org" {
		t.Fatalf("org read %q, %v", buf, err)
	}
	if _, err := st.Write([]byte("hello proxy")); err != nil {
		t.Fatal(err)
	}
	buf = make([]byte, 11)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello proxy" {
		t.Fatalf("proxy read %q, %v", buf, err)
	}
	r.Offline(run)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the relayed connection outlived its session")
	}
}

// onlineRelay serves a local relay on a loopback listener, online on a session whose org end
// accepts every relay stream and sends it on opened.
func onlineRelay(ctx context.Context, t *testing.T, firstByte time.Duration, opened chan<- *runnerwire.Stream) (*localRelay, string) {
	t.Helper()
	orgConn, runConn := runnerwire.Loopback()
	org := runnerwire.NewPeer(orgConn, runnerwire.PeerConfig{Org: true, OnOpen: func(s *runnerwire.Stream, _ runnerwire.Open) error {
		opened <- s
		return nil
	}})
	run := runnerwire.NewPeer(runConn, runnerwire.PeerConfig{})
	go func() { _ = org.Run(ctx) }()
	go func() { _ = run.Run(ctx) }()
	r := &localRelay{ctx: ctx, pair: pair("127.0.0.1", "host-gateway"), listeners: map[uint16]net.Listener{}, conns: map[net.Conn]*runnerwire.Peer{},
		firstByte: firstByte}
	t.Cleanup(func() { _ = r.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.listeners[1] = ln
	go r.serve(ln)
	r.Online(run)
	return r, ln.Addr().String()
}

// A connection that sends nothing opens no relay stream and is closed after the first-byte wait;
// one past the cap on connections yet to send a byte is closed at once, with a warning.
func TestRunnerRelayBoundsSilentAndExcessConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened := make(chan *runnerwire.Stream, 4)
	_, addr := onlineRelay(ctx, t, 100*time.Millisecond, opened)

	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = silent.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := silent.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("a silent connection was not closed by the first-byte wait: %v", err)
	}
	select {
	case <-opened:
		t.Fatal("a silent connection opened a relay stream")
	default:
	}

	var logs strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	full, fullAddr := onlineRelay(ctx, t, 0, opened)
	full.mu.Lock()
	full.waiting = maxLocalRelays
	full.mu.Unlock()
	extra, err := net.Dial("tcp", fullAddr)
	if err != nil {
		t.Fatal(err)
	}
	_ = extra.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("a connection past the cap was held open: %v", err)
	}
	full.mu.Lock() // the warning is written under it
	defer full.mu.Unlock()
	if !strings.Contains(logs.String(), "closed at the cap") {
		t.Fatalf("no warning for a connection closed at the cap: %q", logs.String())
	}
}

// Established relays do not count against the cap: with maxLocalRelays relays open, a new
// connection that sends bytes still opens its own stream.
func TestRunnerRelayCapCountsOnlyConnectionsYetToSpeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened := make(chan *runnerwire.Stream, maxLocalRelays+1)
	_, addr := onlineRelay(ctx, t, 0, opened)
	for i := range maxLocalRelays + 1 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-opened:
		case <-ctx.Done():
			t.Fatalf("relay %d of %d opened no stream", i+1, maxLocalRelays+1)
		}
	}
}

// WARDYN_RELAY_ALLOWED_SOURCES is off unless set: no list admits every source. With a list, a
// connection from outside it is closed before it can open a relay stream, and one from inside relays.
func TestRunnerRelayAllowedSourcesNarrowOnlyWhenSet(t *testing.T) {
	if got, err := parseRelaySources(""); err != nil || got != nil {
		t.Fatalf("unset = %v, %v; want no list (every source admitted)", got, err)
	}
	if got, err := parseRelaySources(" 172.18.0.0/16, 10.1.2.3 "); err != nil ||
		!slices.Equal(got, []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16"), netip.MustParsePrefix("10.1.2.3/32")}) {
		t.Fatalf("parse = %v, %v", got, err)
	}
	if _, err := parseRelaySources("172.18.0.0/16,not-an-address"); err == nil {
		t.Fatal("a value that is neither a prefix nor an address was accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		list  string
		relay bool
	}{{"", true}, {"10.0.0.0/8", false}, {"10.0.0.0/8,127.0.0.0/8", true}} {
		opened := make(chan *runnerwire.Stream, 1)
		r, addr := onlineRelay(ctx, t, 0, opened)
		src, err := parseRelaySources(tc.list)
		if err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.sources = src
		r.mu.Unlock()
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if tc.relay {
			if _, err := c.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-opened:
			case <-ctx.Done():
				t.Fatalf("list %q: a connection from loopback opened no relay stream", tc.list)
			}
		} else {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("list %q: a connection from outside the list was held open: %v", tc.list, err)
			}
			select {
			case <-opened:
				t.Fatalf("list %q: a connection from outside the list opened a relay stream", tc.list)
			default:
			}
		}
		_ = c.Close()
	}
}

func TestRunnerRelayAllowedSourcesReadMappedPrefixesAndRefuseAnEmptyList(t *testing.T) {
	for _, v := range []string{" ", ",", " , ,"} {
		if got, err := parseRelaySources(v); err == nil {
			t.Fatalf("%q = %v, nil; a value that names no prefix must be refused, not read as no list", v, got)
		}
	}
	if got, err := parseRelaySources(""); err != nil || got != nil {
		t.Fatalf("empty = %v, %v; want no list", got, err)
	}
	for in, want := range map[string]string{"::ffff:10.1.0.0/112": "10.1.0.0/16", "::ffff:10.1.2.3": "10.1.2.3/32"} {
		if got, err := parseRelaySources(in); err != nil || !slices.Equal(got, []netip.Prefix{netip.MustParsePrefix(want)}) {
			t.Fatalf("%q = %v, %v; want [%s]", in, got, err, want)
		}
	}
	if got, err := parseRelaySources("::ffff:0:0/95"); err == nil {
		t.Fatalf("a mapped prefix shorter than /96 was accepted: %v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened := make(chan *runnerwire.Stream, 1)
	r, addr := onlineRelay(ctx, t, 0, opened)
	src, err := parseRelaySources("::ffff:127.0.0.0/104")
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.sources = src
	r.mu.Unlock()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal("a mapped loopback prefix opened no relay stream for a connection from loopback")
	}
}

// A native engine with no source list is warned about once; a list, or a VM-backed engine, is not.
func TestWarnOpenRelay(t *testing.T) {
	var logs strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	list := []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}
	warnOpenRelay(t.Context(), dockerEngine{native: true}, list)
	warnOpenRelay(t.Context(), dockerEngine{}, nil)
	if logs.Len() != 0 {
		t.Fatalf("warned: %s", logs.String())
	}
	warnOpenRelay(t.Context(), dockerEngine{native: true}, nil)
	if got := strings.Count(logs.String(), envRelaySources); got != 1 {
		t.Fatalf("%d warnings, want 1: %s", got, logs.String())
	}
}
