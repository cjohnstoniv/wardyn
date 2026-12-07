// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestSSHKeyExchanges_OpenSSHClient runs the system ssh(1) against an x/crypto server with the gateway's lists.
// With OpenSSH 10 (which offers mlkem768x25519-sha256 first) the standard list negotiates the hybrid; under
// require a client limited to a classical exchange is refused. Skipped where ssh(1) is absent; the hybrid half
// is skipped where it predates mlkem768x25519-sha256. With WARDYN_REQUIRE_INTEROP=1 (hosted CI) either is a failure.
func TestSSHKeyExchanges_OpenSSHClient(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		if os.Getenv("WARDYN_REQUIRE_INTEROP") != "" {
			t.Fatal("WARDYN_REQUIRE_INTEROP is set and there is no ssh(1) on this host")
		}
		t.Skip("no ssh(1) on this host")
	}
	kexes, _ := exec.Command("ssh", "-Q", "kex").Output()
	if strings.Contains(string(kexes), ssh.KeyExchangeMLKEM768X25519) {
		if out := openSSHAgainst(t, SSHKeyExchanges(false, false)); !strings.Contains(out, "kex: algorithm: "+ssh.KeyExchangeMLKEM768X25519) {
			t.Fatalf("OpenSSH did not negotiate the hybrid with the standard list:\n%s", out)
		}
	} else {
		if os.Getenv("WARDYN_REQUIRE_INTEROP") != "" {
			t.Fatal("WARDYN_REQUIRE_INTEROP is set and this ssh(1) predates mlkem768x25519-sha256")
		}
		t.Log("this ssh(1) predates mlkem768x25519-sha256; only the require refusal is checked")
	}
	if out := openSSHAgainst(t, SSHKeyExchanges(false, true), "-o", "KexAlgorithms=curve25519-sha256"); !strings.Contains(out, "no matching key exchange method") {
		t.Fatalf("require did not refuse a classical-only OpenSSH client:\n%s", out)
	}
}

// openSSHAgainst serves one x/crypto handshake with kex (no auth method is offered, so the client stops at
// authentication) and returns ssh(1)'s verbose output.
func openSSHAgainst(t *testing.T, kex []string, args ...string) string {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, errNoAuth
	}}
	srv.KeyExchanges = kex
	srv.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _, _, _ = ssh.NewServerConn(c, srv)
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append([]string{"-v", "-F", "/dev/null", "-p", port, "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "IdentitiesOnly=yes", "-o", "IdentityFile=/dev/null"},
		append(args, "probe@"+host, "true")...)...)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

var errNoAuth = errors.New("no auth")
