// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

// TestPQSkew_PeerDialRefusesAClassicalReplica: a replica's peer dial negotiates a hybrid with a replica built
// with Go's defaults, and refuses a classical-only one by name, before the WebSocket upgrade is written.
func TestPQSkew_PeerDialRefusesAClassicalReplica(t *testing.T) {
	blob, err := hoptls.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := hoptls.ParseCA(blob)
	cert, err := ca.ServingCert("wardynd", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca.CertPEM)
	for _, tc := range []struct {
		groups []tls.CurveID
		hybrid bool
	}{{nil, true}, {[]tls.CurveID{tls.X25519, tls.CurveP256}, false}} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			_ = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}, CurvePreferences: tc.groups}).Handshake()
		}()
		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
		c := tls.Client(raw, ClientTLS(PeerConfig{Roots: roots, ServerName: "wardynd"}))
		err = c.Handshake()
		_ = raw.Close()
		if tc.hybrid {
			if err != nil || !hoptls.IsHybrid(c.ConnectionState().CurveID) {
				t.Fatalf("default replica: err %v", err)
			}
			continue
		}
		if !errors.Is(err, hoptls.ErrClassicalPeer) {
			t.Fatalf("classical replica: err = %v, want ErrClassicalPeer", err)
		}
	}
}
