// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer safe to Write from a running command's
// goroutine while the test polls it with String() on another — plain
// bytes.Buffer is not safe for that, which is exactly why a test that needs
// to observe a command's output AS IT STARTS (rather than only after it has
// fully stopped) cannot just poll an ordinary bytes.Buffer instead of
// sleeping a guessed duration.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// `wardyn proxy-relay` is an UNAUTHENTICATED TCP relay onto the operator's
// corporate proxy, and neither half of it was covered: relayConn was 0% and the
// listen default was unpinned, so narrowing or widening the exposure was a
// silent edit. Both checks run on loopback with no daemon and no egress.

// The listen default is a SECURITY decision the command's own doc calls out
// ("this exposes the corp proxy to anything that can reach the listen
// address"). 0.0.0.0 is deliberate — a VM-backed Docker host cannot reach the
// host's loopback, which is the whole reason this command exists — so a change
// to it has to be a change somebody makes on purpose.
func TestProxyRelay_ListenDefaults(t *testing.T) {
	cmd := setupProxyRelayCmd()
	for _, tc := range []struct{ flag, want string }{
		{"listen-addr", "0.0.0.0"},
		{"target-host", "127.0.0.1"},
	} {
		f := cmd.Flags().Lookup(tc.flag)
		if f == nil {
			t.Fatalf("proxy-relay has no --%s flag", tc.flag)
		}
		if f.DefValue != tc.want {
			t.Errorf("--%s defaults to %q, want %q — this is the exposure surface of an unauthenticated relay onto the corp proxy; change it deliberately or not at all", tc.flag, f.DefValue, tc.want)
		}
	}
}

// relayConn must pump bytes BOTH ways and close both sides when either
// finishes: a relay that only copies one direction hangs every CONNECT, and one
// that never closes leaks a goroutine and a socket per sandbox connection.
func TestRelayConn_PumpsBothWaysAndClosesOnEitherSide(t *testing.T) {
	// Stand in for the corp proxy: echo a greeting, then uppercase-echo.
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer upstream.Close()
	go func() {
		c, aerr := upstream.Accept()
		if aerr != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		buf := make([]byte, 64)
		n, rerr := c.Read(buf)
		if rerr != nil {
			return
		}
		_, _ = c.Write(buf[:n])
	}()

	// The "client" is one end of a socket pair; relayConn gets the other.
	clientSide, relaySide := net.Pipe()
	defer clientSide.Close()
	done := make(chan struct{})
	go func() { relayConn(relaySide, upstream.Addr().String(), time.Minute); close(done) }()

	_ = clientSide.SetDeadline(time.Now().Add(5 * time.Second))
	const banner = "HTTP/1.1 200 Connection established\r\n\r\n"
	greeting := make([]byte, len(banner))
	if _, err := io.ReadFull(clientSide, greeting); err != nil {
		t.Fatalf("upstream -> client: %v", err)
	}
	if string(greeting) != banner {
		t.Errorf("upstream -> client carried %q, want %q", greeting, banner)
	}
	if _, err := clientSide.Write([]byte("PING")); err != nil {
		t.Fatalf("client -> upstream: %v", err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(clientSide, echo); err != nil {
		t.Fatalf("client -> upstream -> client: %v", err)
	}
	if string(echo) != "PING" {
		t.Errorf("round trip carried %q, want PING", echo)
	}

	// The upstream closing must tear the whole relay down, not leave it pumping.
	clientSide.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("relayConn did not return after the client side closed — every connection leaks a goroutine and two sockets")
	}
}

// A corp proxy that is not listening must not hang the accept loop: relayConn
// closes the client and returns, so the sandbox sees a closed connection and
// wardyn-proxy reports the failure.
func TestRelayConn_UnreachableUpstreamClosesTheClient(t *testing.T) {
	dead := "127.0.0.1:1" // nothing listens there; a freed port could be taken by another process

	clientSide, relaySide := net.Pipe()
	defer clientSide.Close()
	done := make(chan struct{})
	go func() { relayConn(relaySide, dead, time.Minute); close(done) }()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("relayConn hung on an unreachable upstream")
	}
	_ = clientSide.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := clientSide.Read(make([]byte, 1)); err == nil {
		t.Error("the client side stayed open after the upstream dial failed")
	}
}

// The relay asks no one who they are, so a target off this computer is refused before anything is dialled.
func TestProxyRelay_RefusesATargetThatIsNotLoopback(t *testing.T) {
	for _, host := range []string{"10.0.0.5", "0.0.0.0", "proxy.example", ""} {
		cmd := setupProxyRelayCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"18080", "3128", "--target-host", host})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "is not a loopback address") {
			t.Errorf("--target-host %q: err = %v, want the loopback refusal", host, err)
		}
	}
}

// Past the cap a connection is closed rather than held, and one that carries nothing is closed after idle,
// which frees its slot.
func TestServeProxyRelay_CapsAndIdlesOut(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const idle = 500 * time.Millisecond
	go func() { _ = serveProxyRelay(ln, upstream.Addr().String(), 1, idle) }()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		return c
	}
	echo := func(c net.Conn) error {
		if _, err := c.Write([]byte("x")); err != nil {
			return err
		}
		_, err := io.ReadFull(c, make([]byte, 1))
		return err
	}
	held := dial()
	if err := echo(held); err != nil {
		t.Fatalf("the first connection: %v", err)
	}
	if err := echo(dial()); err == nil {
		t.Error("a connection past the cap was relayed")
	}
	start := time.Now()
	if _, err := held.Read(make([]byte, 1)); err == nil {
		t.Fatal("want the quiet connection closed")
	}
	if waited := time.Since(start); waited > 4*time.Second {
		t.Fatalf("the quiet connection was still open after %v, want it closed after %v", waited, idle)
	}
	// Its slot is free once relayConn has returned.
	for deadline := time.Now().Add(5 * time.Second); echo(dial()) != nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the idle connection's slot was never freed")
		}
	}
}

// The default is a SECURITY decision that TestProxyRelay_ListenDefaults pins,
// and it was nowhere in the operator's view: the caveat
// ("this exposes the corp proxy to anything that can reach the listen address")
// lived only in a source comment, so `--help` described 0.0.0.0 as merely
// "address to listen on" and the running relay printed only which ports it was
// forwarding. Nothing changes the default here — it says out loud what the
// default does.
func TestProxyRelay_SaysWhatTheDefaultExposes(t *testing.T) {
	long := setupProxyRelayCmd().Long
	for _, want := range []string{"UNAUTHENTICATED", "0.0.0.0", "every interface", "--listen-addr"} {
		if !strings.Contains(long, want) {
			t.Errorf("`proxy-relay --help` never says %q:\n%s", want, long)
		}
	}
}

// The running relay must say it too — an operator who started it from a script
// never reads --help, and this line is printed next to the address it describes.
func TestProxyRelay_WarnsOnANonLoopbackBind(t *testing.T) {
	for _, tc := range []struct {
		addr string
		warn bool
	}{
		{"0.0.0.0", true},
		{"", true},
		{"192.168.1.5", true},
		{"127.0.0.1", false},
		{"::1", false},
		{"localhost", false},
		{" LOCALHOST ", false},
	} {
		got := relayExposureWarning(tc.addr)
		if (got != "") != tc.warn {
			t.Errorf("relayExposureWarning(%q) = %q, want warn=%v", tc.addr, got, tc.warn)
		}
		if tc.warn && !strings.Contains(got, "unauthenticated") {
			t.Errorf("relayExposureWarning(%q) = %q, want it to name the relay as unauthenticated", tc.addr, got)
		}
	}
}

// the running relay's exposure warning was printed to stdout, next
// to informational lines a script piping stdout (to a log, to `tee`) would
// otherwise capture cleanly — a WARNING has no business there. The listen
// bind default (0.0.0.0) is untouched; only where this one line goes moves.
func TestProxyRelay_WarningGoesToStderrNotStdout(t *testing.T) {
	// Stand in for the corp proxy so the readiness probe succeeds.
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, proxyPort, err := net.SplitHostPort(upstream.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	var out syncBuffer
	var errOut bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	// The command takes a listen port, never 0, so the test picks a free one, and picks again when another
	// process took it before the bind (the command then returns its listen error at once).
	for try := 1; ; try++ {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listenPort := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()
		cmd := setupProxyRelayCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetContext(ctx)
		cmd.SetArgs([]string{listenPort, proxyPort})
		go func() { done <- cmd.Execute() }()
		// Wait for the listener to actually bind and print, rather than sleeping a
		// guessed duration: a slow CI host can make any fixed sleep flaky in
		// either direction (too short to have bound yet, or long enough to mask a
		// real regression).
		deadline := time.Now().Add(3 * time.Second)
		for !strings.Contains(out.String(), "relaying") && len(done) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if strings.Contains(out.String(), "relaying") {
			break
		}
		if len(done) == 0 || try == 20 {
			t.Fatal("proxy-relay never printed its relaying line")
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), "listen on") {
			t.Fatalf("proxy-relay exited before it listened: %v", err)
		}
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy-relay did not stop after ctx cancellation")
	}

	if strings.Contains(out.String(), "WARNING") {
		t.Errorf("the exposure warning is on stdout:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "WARNING") {
		t.Errorf("the exposure warning never reached stderr:\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}
}
