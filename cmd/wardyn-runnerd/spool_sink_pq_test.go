// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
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
		cs, srvErr := sinkHandshake(t, s.tls, &tls.Config{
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

func sinkHandshake(t *testing.T, srv, cli *tls.Config) (tls.ConnectionState, error) {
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
	return c.ConnectionState(), <-done
}

// lockedBuffer is a log sink a test reads while a session goroutine writes it.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The decision sink names a classical-only proxy in its log when the connection goes through handle, where the
// handshake error is otherwise dropped: the proxy sees only a bad certificate alert.
func TestPQSkew_SpoolSinkLogsAClassicalProxyThroughHandle(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := newSinkHarness(t)
	c, err := tls.Dial("tcp", h.addr, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // the test checks the sink's group refusal, not its key
		NextProtos:         []string{proxy.SinkALPN}, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519},
	})
	if err == nil { // TLS 1.3 may finish the client's side before the server's alert arrives
		c.Close()
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(logs.String(), "decision sink refused a peer") {
			break
		}
	}
	if out := logs.String(); !strings.Contains(out, "decision sink refused a peer") || !strings.Contains(out, "hybrid post-quantum") {
		t.Fatalf("the refusal of a classical-only proxy was not logged by name:\n%s", out)
	}
}
