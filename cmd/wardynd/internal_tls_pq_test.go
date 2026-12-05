// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

// TestPQSkew_InternalListenerRefusesAClassicalPeer: the internal listener (proxies, the ingest, other
// replicas) negotiates a hybrid with a released Go client, and refuses a classical-only one by name.
func TestPQSkew_InternalListenerRefusesAClassicalPeer(t *testing.T) {
	hop, err := loadHopTLS(context.Background(), unlocked(mapKeyStore{}), "https://127.0.0.1:8443")
	if err != nil {
		t.Fatal(err)
	}
	refused := make(chan error, 4)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hoptls.IsHybrid(r.TLS.CurveID) {
			t.Errorf("served over %s", hoptls.GroupName(r.TLS.CurveID))
		}
	}))
	srv.TLS = hop.server.Clone()
	verify := srv.TLS.VerifyConnection
	srv.TLS.VerifyConnection = func(cs tls.ConnectionState) error {
		err := verify(cs)
		if err != nil {
			refused <- err
		}
		return err
	}
	srv.StartTLS()
	defer srv.Close()

	released, _ := hoptls.ClientConfig(hop.caPEM)
	released.CurvePreferences = nil // a released proxy: Go's defaults
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: released}, Timeout: 5 * time.Second}
	resp, err := c.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("a client with Go's defaults: %v", err)
	}
	_ = resp.Body.Close()

	classical := released.Clone()
	classical.CurvePreferences, classical.VerifyConnection = []tls.CurveID{tls.X25519, tls.CurveP256}, nil
	c = &http.Client{Transport: &http.Transport{TLSClientConfig: classical}, Timeout: 5 * time.Second}
	if resp, err := c.Get(srv.URL + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a classical-only client was served")
	}
	select {
	case err := <-refused:
		if !errors.Is(err, hoptls.ErrClassicalPeer) {
			t.Fatalf("refusal = %v, want ErrClassicalPeer", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the listener did not name its refusal")
	}
}
