// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

// TestPQSkew_SpoolSinkRefusesAClassicalProxy: the decision sink negotiates a hybrid with a proxy built with
// Go's defaults (every release since v0.10.1), and refuses a classical-only one by name.
func TestPQSkew_SpoolSinkRefusesAClassicalProxy(t *testing.T) {
	cert, _, err := loadOrCreateSinkCert(filepath.Join(t.TempDir(), "sink.key"))
	if err != nil {
		t.Fatal(err)
	}
	s := newSpoolSink(spoolSinkOptions{Cert: cert})
	for _, tc := range []struct {
		groups []tls.CurveID
		hybrid bool
	}{{nil, true}, {[]tls.CurveID{tls.X25519, tls.CurveP256}, false}} {
		srvErr, cs := sinkHandshake(t, s.tls, &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // the test checks the server's group refusal, not its key
			NextProtos:         []string{proxy.SinkALPN}, MinVersion: tls.VersionTLS13, CurvePreferences: tc.groups,
		})
		if tc.hybrid {
			if srvErr != nil || !hoptls.IsHybrid(cs.CurveID) {
				t.Fatalf("default client: err %v, group %s", srvErr, hoptls.GroupName(cs.CurveID))
			}
			continue
		}
		if !errors.Is(srvErr, hoptls.ErrClassicalPeer) {
			t.Fatalf("classical client: server err = %v, want ErrClassicalPeer", srvErr)
		}
	}
}

func sinkHandshake(t *testing.T, srv, cli *tls.Config) (error, tls.ConnectionState) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		done <- tls.Server(c, srv).Handshake()
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	c := tls.Client(raw, cli)
	_ = c.Handshake()
	return <-done, c.ConnectionState()
}
