// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// noClose is a wsCloser whose close never reaches the socket: the closer that forgot.
type noClose struct{}

func (noClose) Close(websocket.StatusCode, string) error { return nil }

// A pump whose exec open an eviction cancelled, and whose eviction path never closes the socket, still ends: after
// attachEvictionBackstop it writes the close frame the eviction recorded and returns. A delayed take-over sends the
// take-over's 1008 and reason, which the client handles apart from a lost credential's 4401 (and a spent budget's 1013).
func TestAttachPump_EvictedCancelledOpenClosesAfterTheBackstopWithTheEvictionsOwnFrame(t *testing.T) {
	old := attachEvictionBackstop
	attachEvictionBackstop = 100 * time.Millisecond
	t.Cleanup(func() { attachEvictionBackstop = old })

	for _, c := range []struct {
		name       string
		evict      func(srv *Server, h *attachHolder)
		wantCode   websocket.StatusCode
		wantReason string
	}{
		{"a delayed take-over", func(srv *Server, _ *attachHolder) {
			if prev, _ := srv.evictAttachHolderFor(leaseCovRun, "bob"); prev == nil {
				t.Error("the take-over evicted nobody")
			}
		}, websocket.StatusPolicyViolation, attachTakeoverReason("bob")},
		{"a lost credential", func(_ *Server, h *attachHolder) {
			endAttachAuthority(noClose{}, h, func() {}, false)
		}, attachAuthEndedCode, attachAuthEndedReason},
		{"a spent session budget", func(_ *Server, h *attachHolder) {
			endAttachAuthority(noClose{}, h, func() {}, true)
		}, websocket.StatusTryAgainLater, sessionUnconfirmedReason},
		{"an eviction that recorded no frame", func(_ *Server, h *attachHolder) { h.evicted.Store(true) }, websocket.StatusGoingAway, "session ended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, _, _ := leaseCovServer(t, newLeaseCovLeases(), leaseCovServerOpts{})
			alice := newLeaseCovClient("alice", attachSourceWeb)
			if readOnly, _ := srv.registerAttachHolder(leaseCovRun, alice.h); readOnly {
				t.Fatal("the first client was admitted read-only")
			}
			c.evict(srv, alice.h)
			pumped := make(chan string, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				pumped <- srv.attachPump(r.Context(), conn, leaseCovRun, alice.h, nil, func() error { return errAttachCancelled })
			}))
			t.Cleanup(ts.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			t.Cleanup(cancel)
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.CloseNow() })
			_, _, err = conn.Read(ctx)
			var ce websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != c.wantCode || ce.Reason != c.wantReason {
				t.Fatalf("the socket ended with %v, want close %d %q", err, c.wantCode, c.wantReason)
			}
			select {
			case <-pumped:
			case <-time.After(5 * time.Second):
				t.Fatal("the pump did not end after the backstop closed its socket")
			}
		})
	}
}
