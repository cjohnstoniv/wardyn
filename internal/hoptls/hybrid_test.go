// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hoptls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"slices"
	"testing"
	"time"
)

// hopPair returns a server config with a cert from a fresh internal CA and a client config trusting it.
func hopPair(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	now := time.Now()
	blob, err := NewCA(now)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseCA(blob)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.ServingCert("wardynd", now)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		&tls.Config{RootCAs: pool, ServerName: "wardynd", MinVersion: tls.VersionTLS13}
}

// handshake runs both ends over loopback TCP (a net.Pipe deadlocks when one end writes an alert while the
// other is still writing its flight) and returns each end's error and the client's state.
func handshake(srv, cli *tls.Config) (cs tls.ConnectionState, srvErr, cliErr error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return cs, err, err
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
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		done <- tls.Server(c, srv).Handshake()
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		return cs, err, err
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	c := tls.Client(raw, cli)
	cliErr = c.Handshake()
	if cliErr != nil {
		_ = raw.Close()
	}
	cs = c.ConnectionState()
	return cs, <-done, cliErr
}

func TestRequireHybrid_BothEndsNegotiateAHybrid(t *testing.T) {
	srv, cli := hopPair(t)
	cs, srvErr, cliErr := handshake(RequireHybrid(srv), RequireHybrid(cli))
	if srvErr != nil || cliErr != nil {
		t.Fatalf("handshake: server %v, client %v", srvErr, cliErr)
	}
	if !IsHybrid(cs.CurveID) {
		t.Fatalf("negotiated %s, want a hybrid group", GroupName(cs.CurveID))
	}
}

// A peer built with Go's defaults (every released runner and proxy since v0.10.1) offers the hybrids.
func TestRequireHybrid_DefaultGoPeerConnects(t *testing.T) {
	srv, cli := hopPair(t)
	if cs, srvErr, cliErr := handshake(RequireHybrid(srv), cli); srvErr != nil || cliErr != nil || !IsHybrid(cs.CurveID) {
		t.Fatalf("default client: server %v, client %v, group %s", srvErr, cliErr, GroupName(cs.CurveID))
	}
	srv, cli = hopPair(t)
	if cs, srvErr, cliErr := handshake(srv, RequireHybrid(cli)); srvErr != nil || cliErr != nil || !IsHybrid(cs.CurveID) {
		t.Fatalf("default server: server %v, client %v, group %s", srvErr, cliErr, GroupName(cs.CurveID))
	}
}

func TestRequireHybrid_NamesItsRefusalOfAClassicalPeer(t *testing.T) {
	for _, classical := range [][]tls.CurveID{{tls.X25519}, {tls.CurveP256}, {tls.CurveP384, tls.CurveP521}} {
		// A FIPS process does not offer X25519 at all, so its handshake fails before the group check and names
		// no classical peer. TestHybridGroups_FIPSUsesOnlyTheSecPGroups covers the FIPS refusal of X25519.
		if fipsMode() && slices.Contains(classical, tls.X25519) {
			continue
		}
		srv, cli := hopPair(t)
		cli.CurvePreferences = classical
		_, srvErr, _ := handshake(RequireHybrid(srv), cli)
		if !errors.Is(srvErr, ErrClassicalPeer) {
			t.Fatalf("server facing a %v-only client: err = %v, want ErrClassicalPeer", classical, srvErr)
		}
		srv, cli = hopPair(t)
		srv.CurvePreferences = classical
		_, _, cliErr := handshake(srv, RequireHybrid(cli))
		if !errors.Is(cliErr, ErrClassicalPeer) {
			t.Fatalf("client facing a %v-only server: err = %v, want ErrClassicalPeer", classical, cliErr)
		}
	}
}

func TestRequireHybrid_KeepsTheCallersVerifyConnection(t *testing.T) {
	srv, cli := hopPair(t)
	want := errors.New("pin mismatch")
	cli.VerifyConnection = func(tls.ConnectionState) error { return want }
	if _, _, cliErr := handshake(RequireHybrid(srv), RequireHybrid(cli)); !errors.Is(cliErr, want) {
		t.Fatalf("client err = %v, want the caller's own check to run", cliErr)
	}
}

func TestHybridGroups_FIPSUsesOnlyTheSecPGroups(t *testing.T) {
	// The standard list is for a process not in FIPS mode; a FIPS process already has the FIPS list.
	if !fipsMode() {
		if got := HybridGroups(); !slices.Equal(got, []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}) {
			t.Fatalf("standard list = %v", got)
		}
	}
	orig := fipsMode
	fipsMode = func() bool { return true }
	t.Cleanup(func() { fipsMode = orig })
	if got := HybridGroups(); !slices.Equal(got, []tls.CurveID{tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}) {
		t.Fatalf("FIPS list = %v", got)
	}
	cfg := RequireHybrid(&tls.Config{})
	if slices.Contains(cfg.CurvePreferences, tls.X25519MLKEM768) || slices.Contains(cfg.CurvePreferences, tls.X25519) {
		t.Fatalf("FIPS offers an X25519 group: %v", cfg.CurvePreferences)
	}
	// An X25519MLKEM768 peer is refused on FIPS even though it is a hybrid.
	if err := cfg.VerifyConnection(tls.ConnectionState{CurveID: tls.X25519MLKEM768}); !errors.Is(err, ErrClassicalPeer) {
		t.Fatalf("FIPS accepted X25519MLKEM768: %v", err)
	}
}
