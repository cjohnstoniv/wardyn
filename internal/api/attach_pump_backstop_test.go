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

// A pump whose exec open an eviction cancelled, and whose eviction path never closes the socket, still ends: after
// attachEvictionBackstop it writes the eviction's close frame, so the client reads 4401 and the pump returns.
func TestAttachPump_EvictedCancelledOpenClosesAfterTheBackstop(t *testing.T) {
	old := attachEvictionBackstop
	attachEvictionBackstop = 100 * time.Millisecond
	t.Cleanup(func() { attachEvictionBackstop = old })

	srv, _, _ := leaseCovServer(t, newLeaseCovLeases(), leaseCovServerOpts{})
	alice := newLeaseCovClient("alice", attachSourceWeb)
	if readOnly, _ := srv.registerAttachHolder(leaseCovRun, alice.h); readOnly {
		t.Fatal("the first client was admitted read-only")
	}
	alice.h.evicted.Store(true)
	pumped := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		pumped <- srv.attachPump(r.Context(), c, leaseCovRun, alice.h, nil, func() error { return errAttachCancelled })
	}))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	_, _, err = c.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != attachAuthEndedCode || ce.Reason != attachAuthEndedReason {
		t.Fatalf("the socket ended with %v, want close %d %q", err, attachAuthEndedCode, attachAuthEndedReason)
	}
	select {
	case <-pumped:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump did not end after the backstop closed its socket")
	}
}
