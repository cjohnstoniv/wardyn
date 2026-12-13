// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// shutdownWithTunnel runs Server.Shutdown on a proxy that has one tracked tunnel
// handler. The handler waits for Shutdown to begin, lingers for linger, emits one
// decision and returns; a handler that never returns waits for the test's end.
func shutdownWithTunnel(t *testing.T, linger time.Duration, neverEnds bool, timeout time.Duration) (shutdownErr error, took time.Duration, reported func() int) {
	t.Helper()
	p, _ := newTestProxy(t, types.RunPolicySpec{}, "127.0.0.1:1", nil, nil)
	var mu sync.Mutex
	got := 0
	p.sink.wg.Add(1)
	go func() {
		defer p.sink.wg.Done()
		for range p.sink.ch {
			mu.Lock()
			got++
			mu.Unlock()
		}
	}()
	began := make(chan struct{})
	srv := &Server{proxy: p, sink: p.sink, http: &http.Server{}}
	srv.http.RegisterOnShutdown(func() { close(began) })

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	conn, peer := net.Pipe()
	t.Cleanup(func() { _ = conn.Close(); _ = peer.Close() })
	untrack := p.trackTunnel(conn)
	go func() {
		defer untrack()
		<-began
		if neverEnds {
			<-stop
			return
		}
		time.Sleep(linger)
		p.sink.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Allow, "policy:allowed"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	err := srv.Shutdown(ctx)
	return err, time.Since(start), func() int { mu.Lock(); defer mu.Unlock(); return got }
}

// A decision a tunnel handler emits while Shutdown runs is reported: Shutdown waits for the
// handler before the sink closes, so the row is neither lost nor counted as dropped.
func TestServer_ShutdownWaitsForTunnelHandlers(t *testing.T) {
	err, _, reported := shutdownWithTunnel(t, 200*time.Millisecond, false, 10*time.Second)
	if err != nil {
		t.Fatalf("Shutdown = %v, want nil: the handler's decision was dropped", err)
	}
	if n := reported(); n != 1 {
		t.Fatalf("decisions reported = %d, want 1", n)
	}
}

// A handler that never ends does not hold Shutdown past the drain reserve.
func TestServer_ShutdownStopsWaitingForAHandlerThatNeverEnds(t *testing.T) {
	_, took, _ := shutdownWithTunnel(t, 0, true, 4*time.Second)
	if took > 3500*time.Millisecond {
		t.Fatalf("Shutdown took %v, want it back within its deadline", took)
	}
}

// A tunnel that reaches trackTunnel once Shutdown has begun waiting is closed and not counted:
// it neither blocks the wait nor misuses it.
func TestServer_TunnelAfterTheShutdownWaitBeganIsClosedAndNotCounted(t *testing.T) {
	p, _ := newTestProxy(t, types.RunPolicySpec{}, "127.0.0.1:1", nil, nil)
	held, heldPeer := net.Pipe()
	t.Cleanup(func() { _ = held.Close(); _ = heldPeer.Close() })
	release := p.trackTunnel(held)

	waited := make(chan struct{})
	go func() { p.waitTunnels(10 * time.Second); close(waited) }()
	if !gateEventually(5*time.Second, func() bool {
		p.tunnelMu.Lock()
		defer p.tunnelMu.Unlock()
		return p.tunnelsClosing
	}) {
		t.Fatal("waitTunnels never began")
	}

	late, latePeer := net.Pipe()
	t.Cleanup(func() { _ = late.Close(); _ = latePeer.Close() })
	p.trackTunnel(late)() // returns at once and counts nothing
	_ = latePeer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := latePeer.Read(make([]byte, 1)); isTimeout(err) {
		t.Fatal("a tunnel tracked after the wait began was left open")
	}
	select {
	case <-waited:
		t.Fatal("the wait ended while a counted tunnel was still running")
	default:
	}
	release()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end once the counted tunnel returned")
	}
}

// A close that reaches only a tunnel's client side ends the upstream leg too, during the wait
// after the client half-closed.
func TestTunnelClientCloseEndsTheUpstreamDuringTheHalfCloseWait(t *testing.T) {
	client, proxyClient := tcpPair(t)
	proxyUpstream, upstream := tcpPair(t)
	p, _ := newTestProxy(t, types.RunPolicySpec{}, "127.0.0.1:1", nil, nil)
	untrack := p.trackTunnel(&bothLegs{Conn: proxyClient, upstream: proxyUpstream})
	defer untrack()
	ended := make(chan struct{})
	go func() { _, _ = tunnel(proxyClient, proxyUpstream); close(ended) }()

	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = upstream.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.ReadAll(upstream) // the client's end of stream reached the silent upstream
	p.waitTunnels(0)            // closes the tracked client connection, as a pause or a drain does
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel stayed open after its client socket was closed")
	}
}
