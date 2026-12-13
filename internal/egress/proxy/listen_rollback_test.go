// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestListenAndServe_ALaterBindFailureReleasesTheEarlierListeners: when the
// agent's listener cannot bind, the sign-in lane's address, bound before it, is
// free again at once and the readiness hook never ran.
func TestListenAndServe_ALaterBindFailureReleasesTheEarlierListeners(t *testing.T) {
	// The agent's address is held by the test; the sign-in lane's is the same port on another loopback
	// address, which nothing holds, so no port is picked and freed.
	taken, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	signin := net.JoinHostPort("127.0.0.3", port)

	p, _ := newTestProxy(t, types.RunPolicySpec{}, "127.0.0.1:1", nil, nil)
	ready := false
	s := &Server{
		proxy:        p,
		http:         &http.Server{Addr: taken.Addr().String(), Handler: p},
		signinListen: signin,
		stopped:      make(chan struct{}),
		onListening:  func() { ready = true },
	}
	if err := s.ListenAndServe(); err == nil {
		t.Fatal("ListenAndServe on an address in use returned nil")
	}
	if ready {
		t.Error("the readiness hook ran although a bind failed")
	}
	ln, err := net.Listen("tcp", signin)
	if err != nil {
		t.Fatalf("sign-in address %s still held after the failed start: %v", signin, err)
	}
	_ = ln.Close()
}
