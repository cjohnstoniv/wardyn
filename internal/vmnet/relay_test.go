// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vmnet

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/cjohnstoniv/wardyn/internal/vmnet/vmnettest"
)

// fakeProxy speaks the proxy's side of the relay contract: asks for allowed
// names park (204), the rest are refused (403); a tunnel echoes what it gets
// after sending banner; refusals and forward requests are recorded.
type fakeProxy struct {
	addr    string
	allowed map[string]bool
	banner  string
	mu      sync.Mutex
	events  []string
	refused []refusal
	dns     []dnsRecord
	tunnel  chan []byte
}

func (f *fakeProxy) note(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *fakeProxy) setBanner(b string) {
	f.mu.Lock()
	f.banner = b
	f.mu.Unlock()
}

func (f *fakeProxy) snapshot() ([]string, []refusal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...), append([]refusal(nil), f.refused...)
}

func startFakeProxy(t *testing.T, allowed ...string) *fakeProxy {
	t.Helper()
	f := &fakeProxy{allowed: map[string]bool{}, tunnel: make(chan []byte, 8)}
	for _, a := range allowed {
		f.allowed[a] = true
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = l.Addr().String()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect:
			stage, flow := r.Header.Get(stageHeader), r.Header.Get(flowHeader)
			f.note(stage + " " + r.Host + " " + flow)
			if !f.allowed[r.Host] {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if stage == "ask" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			c, brw, _ := w.(http.Hijacker).Hijack()
			defer c.Close()
			f.mu.Lock()
			banner := f.banner
			f.mu.Unlock()
			_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
			if banner != "" {
				// A server that speaks first answers after the dial, and the run
				// proxy's tunnel closes both legs once the client leg ends: a
				// relay that half-closes a silent guest's leg loses the banner.
				// Short on purpose: a silent guest sends nothing, so this wait ends by timeout.
				_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				if _, err := brw.Peek(1); err == io.EOF {
					f.tunnel <- nil
					return
				}
				_, _ = io.WriteString(c, banner)
			}
			// The guest's close normally ends the read; the deadline only stops a hang, so it allows a loaded runner.
			_ = c.SetReadDeadline(time.Now().Add(vmnettest.HangGuard))
			b, _ := io.ReadAll(brw)
			f.tunnel <- b
		case r.URL.Path == dnsPath && r.URL.Host == "":
			var q dnsRecord
			_ = json.NewDecoder(r.Body).Decode(&q)
			f.mu.Lock()
			f.dns = append(f.dns, q)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == refusalsPath && r.URL.Host == "":
			var rf refusal
			_ = json.NewDecoder(r.Body).Decode(&rf)
			f.mu.Lock()
			f.refused = append(f.refused, rf)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			f.note("forward " + r.Method + " " + r.URL.String())
			_, _ = io.WriteString(w, "forwarded")
		}
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func newTestRelay(t *testing.T, f *fakeProxy) (*Relay, *vmnettest.Guest) {
	t.Helper()
	rl, err := New(Config{Proxy: f.addr, Dial: ownResolverDial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rl.Close)
	return rl, vmnettest.Attach(t, rl.Serve)
}

// waitFor polls cond for up to 10 s: the relay reports and logs off the guest's path, and a loaded runner can
// hold a report past its next flush.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(vmnettest.HangGuard); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (f *fakeProxy) count(reason string) int {
	_, rs := f.snapshot()
	n := 0
	for _, r := range rs {
		if r.Reason == reason {
			n++
		}
	}
	return n
}

func refusedWith(f *fakeProxy, reason string) func() bool {
	return func() bool { return f.count(reason) > 0 }
}

// firstWrite closes wrote once the first bytes are written.
type firstWrite struct {
	net.Conn
	once  sync.Once
	wrote chan struct{}
}

func (w *firstWrite) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	if n > 0 {
		w.once.Do(func() { close(w.wrote) })
	}
	return n, err
}

func TestRelayTLSFlows(t *testing.T) {
	defer func(h, w, o time.Duration) { helloBudget, firstWait, firstWaitOther = h, w, o }(helloBudget, firstWait, firstWaitOther)
	f := startFakeProxy(t, "origin.test:443", "origin.test:8443", "origin.test:2222")
	_, g := newTestRelay(t, f)
	addr := g.Resolve(t, "origin", "test")

	tlsDial := func(port uint16, sni string) {
		c, err := g.Dial(addr, port, vmnettest.HangGuard)
		if err != nil {
			t.Fatalf("dial :%d: %v", port, err)
		}
		defer c.Close()
		// The ClientHello gets a generous bound of its own and must be written; only the wait for a
		// server answer, which the fake never sends, stays short.
		wc := &firstWrite{Conn: c, wrote: make(chan struct{})}
		tc := tls.Client(wc, &tls.Config{ServerName: sni, InsecureSkipVerify: true})
		_ = c.SetDeadline(time.Now().Add(vmnettest.HangGuard))
		hs := make(chan struct{})
		go func() { _ = tc.Handshake(); close(hs) }()
		select {
		case <-wc.wrote:
		case <-hs:
			select {
			case <-wc.wrote:
			default:
				t.Fatalf(":%d: the client wrote no ClientHello", port)
			}
		}
		// Short on purpose: the fake never answers the handshake, so this wait ends by timeout.
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		<-hs
	}

	t.Run("matching SNI tunnels with the ClientHello first", func(t *testing.T) {
		tlsDial(443, "origin.test")
		select {
		case b := <-f.tunnel:
			if len(b) < 5 || b[0] != 0x16 {
				t.Fatalf("tunnel got %d bytes not starting with a ClientHello", len(b))
			}
		case <-time.After(vmnettest.HangGuard):
			t.Fatal("no tunnel")
		}
		ev, _ := f.snapshot()
		if len(ev) != 2 || !strings.HasPrefix(ev[0], "ask origin.test:443 ") || !strings.HasPrefix(ev[1], "tunnel origin.test:443 ") ||
			strings.Fields(ev[0])[2] != strings.Fields(ev[1])[2] {
			t.Fatalf("events %q: want one ask then one tunnel with the same flow id", ev)
		}
	})
	t.Run("SNI mismatch is refused before any tunnel, on 443 and a granted port", func(t *testing.T) {
		// A ClientHello that reaches the relay after the first-byte wait is classified as silence
		// (first-flight-timeout on 443, a plain tunnel on 8443), so on a loaded runner the default 1s
		// wait on 8443 decided this case. Only the silence cases below shorten the waits.
		firstWaitOther = 10 * time.Second
		defer func() { firstWaitOther = time.Second }()
		for _, port := range []uint16{443, 8443} {
			before, rsBefore := f.snapshot()
			tlsDial(port, "denied.test")
			// Wait for any outcome, not only the expected one, so a different one fails by name.
			waitFor(t, "a refusal report or a tunnel", func() bool {
				ev, rs := f.snapshot()
				return len(rs) > len(rsBefore) || slices.ContainsFunc(ev[len(before):], func(e string) bool { return strings.HasPrefix(e, "tunnel") })
			})
			ev, rs := f.snapshot()
			for _, e := range ev[len(before):] {
				if strings.HasPrefix(e, "tunnel") {
					t.Fatalf(":%d: %q after a mismatched SNI", port, e)
				}
			}
			last := rs[len(rs)-1]
			if last.Reason != "sni-mismatch" {
				t.Fatalf(":%d: report %+v, want sni-mismatch", port, last)
			}
			ask := strings.Fields(ev[len(ev)-1])
			if last.Detail != "denied.test" || last.Host != "origin.test" || last.Flow != ask[2] {
				t.Fatalf(":%d: report %+v, ask %q: the report must name the ask's flow", port, last, ask)
			}
		}
	})
	t.Run("delayed ClientHello is refused", func(t *testing.T) {
		// The relay's own first-flight timer under test, not a test wait.
		helloBudget = 500 * time.Millisecond
		c, err := g.Dial(addr, 443, vmnettest.HangGuard)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = c.Write([]byte{0x16, 3, 1})
		waitFor(t, "sni-missing report", refusedWith(f, "sni-missing"))
	})
	t.Run("nothing sent on 443 is refused", func(t *testing.T) {
		// The relay's own first-flight timer under test, not a test wait.
		firstWait = 500 * time.Millisecond
		c, err := g.Dial(addr, 443, vmnettest.HangGuard)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		waitFor(t, "first-flight-timeout report", refusedWith(f, "first-flight-timeout"))
	})
	t.Run("a server-speaks-first protocol on a granted port tunnels after the wait", func(t *testing.T) {
		f.setBanner("SSH-2.0-origin\r\n")
		defer f.setBanner("")
		c, err := g.Dial(addr, 2222, vmnettest.HangGuard)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// The banner comes after the relay's one-second wait, the tunnel request and the fake proxy's
		// 200 ms check; on a loaded macOS runner a proxy request alone has taken a second. The deadline
		// only stops a hang: the banner ends the read as soon as it arrives.
		_ = c.SetReadDeadline(time.Now().Add(vmnettest.HangGuard))
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || line != "SSH-2.0-origin\r\n" {
			t.Fatalf("banner %q, %v", line, err)
		}
		_, _ = io.WriteString(c, "SSH-2.0-guest\r\n")
		_ = c.Close()
		if got := string(<-f.tunnel); got != "SSH-2.0-guest\r\n" {
			t.Fatalf("the guest's reply reached the upstream as %q", got)
		}
	})
}

func TestRelayRefusals(t *testing.T) {
	f := startFakeProxy(t, "origin.test:443")
	rl, g := newTestRelay(t, f)

	t.Run("a name the proxy refuses resets the SYN", func(t *testing.T) {
		addr := g.Resolve(t, "denied", "test")
		// The reset ends the dial; the bound only stops a hang. A frozen runner can outlast a short one before
		// the relay has asked, and the dial then fails with no ask recorded.
		if c, err := g.Dial(addr, 443, vmnettest.HangGuard); err == nil {
			c.Close()
			t.Fatal("connected to a refused name")
		}
		// Every event is an ask for the refused name. There may be two: an ask slower than the guest's 1s
		// SYN retransmit lets the retransmitted SYN reach the relay after the first reset, as a new flow.
		ev, _ := f.snapshot()
		if len(ev) == 0 || slices.ContainsFunc(ev, func(e string) bool { return !strings.HasPrefix(e, "ask denied.test:443") }) {
			t.Fatalf("events %q", ev)
		}
	})
	t.Run("a literal address is reset at the SYN and reported", func(t *testing.T) {
		if c, err := g.Dial([4]byte{1, 1, 1, 1}, 443, vmnettest.HangGuard); err == nil {
			c.Close()
			t.Fatal("connected to a literal address")
		}
		waitFor(t, "literal-ip report", refusedWith(f, "literal-ip"))
	})
	t.Run("UDP other than DNS is dropped and reported", func(t *testing.T) {
		_ = g.SendUDP([4]byte{8, 8, 8, 8}, 53, []byte("q"))
		waitFor(t, "udp report", refusedWith(f, "udp"))
	})
	t.Run("ICMP and IPv6 frames are dropped and reported", func(t *testing.T) {
		_ = g.SendRaw(0x86dd, make([]byte, 40))
		_ = g.SendRaw(0x0800, ipv4Frame(1)[14:])
		waitFor(t, "ipv6 and icmp drops", func() bool {
			_, rs := f.snapshot()
			kinds := map[string]bool{}
			for _, r := range rs {
				if r.Reason == "dropped-frame" {
					kinds[r.Detail] = true
				}
			}
			return kinds["ipv6"] && kinds["icmp"]
		})
	})
	t.Run("a CR/LF label is REFUSED and never asked", func(t *testing.T) {
		m, err := g.Query([]string{"evil\r\nx", "test"}, dnsmessage.TypeA)
		if err != nil || m.Header.RCode != dnsmessage.RCodeRefused || len(m.Answers) != 0 {
			t.Fatalf("reply %+v %v", m, err)
		}
		if len(rl.names.byName) != 1 {
			t.Fatalf("table holds %d names, want only denied.test", len(rl.names.byName))
		}
	})
	t.Run("port 80 goes as a forward request, not an ask", func(t *testing.T) {
		addr := g.Resolve(t, "origin", "test")
		// Both bounds only stop a hang: the handshake and the reply end the waits. The reply waits on the
		// relay, its dial to the proxy and the proxy's answer, and a stalled macOS runner froze this read
		// past a three-second bound.
		c, err := g.Dial(addr, 80, vmnettest.HangGuard)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "GET /x HTTP/1.1\r\nHost: origin.test\r\nConnection: close\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(vmnettest.HangGuard))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("resp %v %v", resp, err)
		}
		ev, _ := f.snapshot()
		if last := ev[len(ev)-1]; last != "forward GET http://origin.test/x" {
			t.Fatalf("last event %q", last)
		}
	})
}

func TestRelayDropsOversizedFrames(t *testing.T) {
	f := startFakeProxy(t)
	rl, err := New(Config{Proxy: f.addr, Dial: ownResolverDial})
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- rl.Serve(a) }()
	go func() { _, _ = b.Write([]byte{0, 1, 0, 15}) }() // 65,551 bytes: one past the bound
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "out of bounds") {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(vmnettest.HangGuard):
		t.Fatal("an oversized frame length did not end the connection")
	}
}

// A guest that connects and goes silent must not keep Listen alive once its
// context ends.
func TestListenReturnsOnCancelWithIdleGuest(t *testing.T) {
	rl, err := New(Config{Proxy: "127.0.0.1:1", Dial: ownResolverDial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rl.Close)
	path := filepath.Join(t.TempDir(), "vmnet.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rl.Listen(ctx, path) }()
	var c net.Conn
	waitFor(t, "listen socket", func() bool {
		c, err = net.Dial("unix", path)
		return err == nil
	})
	defer c.Close()
	time.Sleep(200 * time.Millisecond) // let Listen accept and start serving
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Listen = %v, want nil", err)
		}
	case <-time.After(vmnettest.HangGuard):
		t.Fatal("Listen still serving an idle guest after cancel")
	}
}
