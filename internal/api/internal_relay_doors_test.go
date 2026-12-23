// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// A runner's relay carries a local run's proxy traffic to the org's internal
// listener and nothing else. Every human entry to a run is a route the relay
// filter refuses, so a runner cannot reach a terminal, a take-over, a ticket
// mint or the UI gateway through its own stream.

// TestRelay_NeverReachesAHumanEntryRoute sends each human door through the relay
// filter with the strongest credential there is (the admin token). The filter
// answers relay_route_refused and the router behind it is never reached.
func TestRelay_NeverReachesAHumanEntryRoute(t *testing.T) {
	srv := New(Config{AdminToken: adminToken, Audit: &syncAudit{}})
	reached := false
	h := srv.relayRoutes(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	run := uuid.New().String()
	base := "/api/v1/runs/" + run
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, base + "/attach?ticket=x"},
		{http.MethodPost, base + "/attach-ticket"},
		{http.MethodPost, base + "/attach/ticket"},
		{http.MethodPost, base + "/attach/takeover"},
		{http.MethodGet, base + "/attach-holder"},
		{http.MethodGet, base + "/sign-in"},
		{http.MethodGet, base + "/files"},
		{http.MethodGet, uiEnterPath + "?run=" + run + "&app=code&ticket=x"},
		{http.MethodGet, "/api/v1/internal/../runs/" + run + "/attach"},
		{http.MethodGet, "/api/v1/internal/%2e%2e/runs/" + run + "/attach"},
	} {
		reached = false
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req = req.WithContext(relayConnContext(req.Context(), relayedConn{runner: uuid.New()}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || reasonOf(t, w) != string(placement.ReasonRelayRouteRefused) {
			t.Errorf("%s %s = %d %s, want 403 relay_route_refused", tc.method, tc.path, w.Code, w.Body.String())
		}
		if reached {
			t.Errorf("%s %s reached the router through the relay", tc.method, tc.path)
		}
	}
}

// TestRelayAllowList_IsInternalOnly: no route the relay serves is outside
// /api/v1/internal/, whatever is classified later.
func TestRelayAllowList_IsInternalOnly(t *testing.T) {
	for route, served := range relayedInternalRoutes {
		_, pattern, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(pattern, "/api/v1/internal/") {
			t.Errorf("relayedInternalRoutes names %q, outside /api/v1/internal/ (served=%v)", route, served)
		}
		// The child-run routes are the run's own token's: its agent starts, reads and kills its own children, so
		// they are the one internal family named "runs".
		if strings.Contains(pattern, "/runs/") && !strings.HasPrefix(pattern, "/api/v1/internal/runs/children") {
			t.Errorf("relayedInternalRoutes names %q: a human run route", route)
		}
	}
}

// TestRelayedViaOrgRoutesAreInternalOnly: the via_org door is the relay's
// alone. Every route that serves it sits under /api/v1/internal/ (run-token
// internalAuth) on the relay allow-list, and a human's admin token is refused.
func TestRelayedViaOrgRoutesAreInternalOnly(t *testing.T) {
	recordings, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{AdminToken: adminToken, Identity: mustIDP(t), Secrets: getErrStore{getErr: secretstore.ErrNotFound}, RecordingStore: recordings})
	var served []string
	walk := func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.Contains(route, "via-org") || strings.Contains(route, "via_org") {
			served = append(served, method+" "+route)
		}
		return nil
	}
	if err := chi.Walk(srv.router, walk); err != nil {
		t.Fatal(err)
	}
	if len(served) != len(viaOrgMethods) {
		t.Errorf("via_org routes = %v, want one per method in %v", served, viaOrgMethods)
	}
	for _, route := range served {
		if _, path, _ := strings.Cut(route, " "); path != "/api/v1"+viaOrgRoutePattern {
			t.Errorf("%s serves via_org outside the internal surface", route)
		}
		if !relayedInternalRoutes[route] {
			t.Errorf("%s is not on the relay allow-list", route)
		}
	}
	for _, m := range viaOrgMethods {
		r := httptest.NewRequest(m, "/api/v1/internal/via-org/"+uuid.NewString()+"/repos", nil)
		r.Header.Set("Authorization", "Bearer "+adminToken)
		w := httptest.NewRecorder()
		panicFails(t, srv.Handler()).ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s via_org with a human admin token = %d %s, want 401", m, w.Code, w.Body.String())
		}
	}
}

// The relay server speaks HTTP/1.1 only, so one relay stream carries one request at a time.
func TestRelayServerSpeaksHTTP1Only(t *testing.T) {
	srv := newRelayHTTPServer(http.NotFoundHandler(), &tls.Config{NextProtos: []string{"h2", "http/1.1"}})
	if srv.TLSNextProto == nil || len(srv.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %v, want a non-nil empty map (it switches h2 off)", srv.TLSNextProto)
	}
	for _, p := range srv.TLSConfig.NextProtos {
		if p == "h2" {
			t.Fatalf("the relay's TLS config still offers h2: %v", srv.TLSConfig.NextProtos)
		}
	}
}

// One runner cannot hold more than maxRelayPerRunner relay streams, and a closed stream frees its slot.
func TestRelayListenerCapsStreamsPerRunner(t *testing.T) {
	var l relayListener
	l.start()
	t.Cleanup(func() { _ = l.Close() })
	a, b := uuid.New(), uuid.New()
	var accepted []net.Conn // the server accepts each stream and holds it open, as a live request would
	for range maxRelayPerRunner {
		c, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		if err := l.offerFor(a, c); err != nil {
			t.Fatalf("stream below the cap refused: %v", err)
		}
		acc, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		accepted = append(accepted, acc)
	}
	over, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close(); _ = over.Close() })
	if err := l.offerFor(a, over); err == nil {
		t.Fatal("a stream past the per-runner cap was accepted")
	}
	other, peer2 := net.Pipe()
	t.Cleanup(func() { _ = peer2.Close(); _ = other.Close() })
	if err := l.offerFor(b, other); err != nil {
		t.Fatalf("another runner was refused by the first runner's cap: %v", err)
	}
	_ = accepted[0].Close()
	_ = accepted[0].Close() // a second Close gives nothing back
	again, peer3 := net.Pipe()
	t.Cleanup(func() { _ = peer3.Close(); _ = again.Close() })
	if err := l.offerFor(a, again); err != nil {
		t.Fatalf("closing a relay stream did not free its slot: %v", err)
	}
	extra, peer4 := net.Pipe()
	t.Cleanup(func() { _ = peer4.Close(); _ = extra.Close() })
	if _, _ = l.Accept(); l.offerFor(a, extra) == nil {
		t.Fatal("a double Close freed two slots")
	}
}

// The relay server keeps the internal listener's bounds (10 s to finish the TLS handshake and the
// request header, 120 s idle between requests): a stream that never sends a handshake is closed and
// gives its runner's relay slot back.
func TestRelayServerBoundsHandshakeAndIdle(t *testing.T) {
	noCert := &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, errors.New("no certificate") }}
	srv := newRelayHTTPServer(http.NotFoundHandler(), noCert)
	if srv.ReadHeaderTimeout != 10*time.Second || srv.IdleTimeout != 120*time.Second {
		t.Fatalf("relay server bounds = handshake/header %v, idle %v; want 10s and 2m0s", srv.ReadHeaderTimeout, srv.IdleTimeout)
	}
	srv.ReadHeaderTimeout = 100 * time.Millisecond
	var l relayListener
	l.start()
	go func() { _ = srv.ServeTLS(&l, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	id := uuid.New()
	c, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	if err := l.offerFor(id, c); err != nil {
		t.Fatal(err)
	}
	held := func() int32 { v, _ := l.held.Load(id); return v.(*atomic.Int32).Load() }
	for i := 0; i < 300 && held() != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := held(); n != 0 {
		t.Fatalf("a stream that never sent a handshake still holds %d relay slot(s) of its runner", n)
	}
}
