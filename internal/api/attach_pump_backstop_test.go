// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// noClose is a wsCloser whose close never reaches the socket: the closer that forgot.
type noClose struct{}

func (noClose) Close(websocket.StatusCode, string) error { return nil }

// backstopClose runs the pump of an evicted h whose exec open was cancelled, and returns the close frame the client
// reads. The pump closes the socket itself after attachEvictionBackstop, as nothing else does.
func backstopClose(t *testing.T, srv *Server, h *attachHolder) websocket.CloseError {
	t.Helper()
	pumped := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		pumped <- srv.attachPump(r.Context(), conn, leaseCovRun, h, nil, func() error { return errAttachCancelled })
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
	if !errors.As(err, &ce) {
		t.Fatalf("the socket ended with %v, want a close frame", err)
	}
	select {
	case <-pumped:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump did not end after the backstop closed its socket")
	}
	return ce
}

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
			ce := backstopClose(t, srv, alice.h)
			if ce.Code != c.wantCode || ce.Reason != c.wantReason {
				t.Fatalf("the socket ended with close %d %q, want close %d %q", ce.Code, ce.Reason, c.wantCode, c.wantReason)
			}
		})
	}
}

// blockedHandoff returns a lease hook that reports its first call on entered and holds that call until release is
// closed: the eviction's lease handoff, still running while the displaced client's pump has already ended.
func blockedHandoff() (hook func(), entered <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	var once sync.Once
	return func() {
		once.Do(func() {
			close(in)
			<-out
		})
	}, in, func() { close(out) }
}

// The close frame is published with the eviction, not after the eviction call returns: a pump whose backstop fires
// while the lease handoff is still running sends the lease-loss or the support-owner frame, not a generic one.
func TestAttachPump_BackstopSendsTheCallersFrameWhileTheEvictionHandoffIsBlocked(t *testing.T) {
	old := attachEvictionBackstop
	attachEvictionBackstop = 100 * time.Millisecond
	t.Cleanup(func() { attachEvictionBackstop = old })

	for _, c := range []struct {
		name       string
		helper     bool
		arm        func(l *leaseCovLeases, hook func())
		evict      func(srv *Server, victim *attachHolder)
		wantReason string
	}{
		{"a lost lease", false,
			func(l *leaseCovLeases, hook func()) { l.beforeRelease = hook },
			func(srv *Server, victim *attachHolder) {
				srv.attachLeaseLost(leaseCovRun, victim, attachLeaseLostReason)
			},
			attachLeaseLostReason},
		{"the owner joining behind a helper", true,
			func(l *leaseCovLeases, hook func()) { l.beforeAcquire = hook },
			func(srv *Server, _ *attachHolder) {
				srv.registerAttachHolder(leaseCovRun, newLeaseCovClient("owner", attachSourceWeb).h)
			},
			supportOwnerJoinedReason},
	} {
		t.Run(c.name, func(t *testing.T) {
			leases := newLeaseCovLeases()
			srv, _, _ := leaseCovServer(t, leases, leaseCovServerOpts{})
			victim := newLeaseCovClient("alice", attachSourceWeb)
			if c.helper {
				victim.h.support = uuid.New()
			}
			if readOnly, _ := srv.registerAttachHolder(leaseCovRun, victim.h); readOnly {
				t.Fatal("the first client was admitted read-only")
			}
			hook, entered, release := blockedHandoff()
			c.arm(leases, hook)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.evict(srv, victim.h)
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the eviction never reached its lease handoff")
			}
			ce := backstopClose(t, srv, victim.h)
			release()
			<-done
			if ce.Code != websocket.StatusPolicyViolation || ce.Reason != c.wantReason {
				t.Fatalf("while the handoff was blocked the socket ended with close %d %q, want %d %q",
					ce.Code, ce.Reason, websocket.StatusPolicyViolation, c.wantReason)
			}
		})
	}
}
