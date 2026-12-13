// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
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
