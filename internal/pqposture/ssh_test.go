// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"bufio"
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSSHKeyExchanges_HybridFirstAndNoX25519UnderOnly(t *testing.T) {
	std := SSHKeyExchanges(false, false)
	if std[0] != ssh.KeyExchangeMLKEM768X25519 {
		t.Fatalf("standard list = %v, want mlkem768x25519-sha256 first", std)
	}
	only := SSHKeyExchanges(true, false)
	for _, k := range only {
		if strings.Contains(k, "25519") {
			t.Fatalf("fips140=only list offers %q: %v", k, only)
		}
	}
	if !slices.Contains(only, ssh.KeyExchangeECDHP256) {
		t.Fatalf("fips140=only list = %v, want the NIST curves", only)
	}
	if got := SSHKeyExchanges(false, true); !slices.Equal(got, []string{ssh.KeyExchangeMLKEM768X25519}) {
		t.Fatalf("require list = %v", got)
	}
	for _, k := range std {
		if k == ssh.InsecureKeyExchangeDH14SHA1 {
			t.Fatalf("standard list offers SHA-1: %v", std)
		}
	}
}

func TestCheckSSHMode(t *testing.T) {
	for _, m := range []string{"", SSHReport, SSHRequire} {
		if err := CheckSSHMode(m, false); err != nil {
			t.Fatalf("%q refused on a standard build: %v", m, err)
		}
	}
	if err := CheckSSHMode(SSHRequire, true); !errors.Is(err, ErrSSHRequireOnFIPS) {
		t.Fatalf("require on FIPS: err = %v", err)
	}
	if err := CheckSSHMode(SSHReport, true); err != nil {
		t.Fatalf("report on FIPS: %v", err)
	}
	if err := CheckSSHMode("only", false); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
}

// A real x/crypto handshake: a client offering only the hybrid connects to the standard list, and a client
// without it is refused under require.
func TestSSHKeyExchanges_NegotiatesTheHybrid(t *testing.T) {
	if fips140.Enforced() {
		t.Skip("this fixture's default transport (AES-GCM with arbitrary IVs) and the hybrid's X25519 half are refused in fips140=only; TestSSHKeyExchanges_PerFIPSMode checks the list")
	}
	if err := sshHandshake(t, SSHKeyExchanges(false, false), []string{ssh.KeyExchangeMLKEM768X25519}); err != nil {
		t.Fatalf("standard list vs hybrid-only client: %v", err)
	}
	if err := sshHandshake(t, SSHKeyExchanges(true, false), []string{ssh.KeyExchangeECDHP256}); err != nil {
		t.Fatalf("fips140=only list vs ecdh-sha2-nistp256 client: %v", err)
	}
	if err := sshHandshake(t, SSHKeyExchanges(false, true), []string{ssh.KeyExchangeCurve25519}); err == nil {
		t.Fatal("require accepted a classical-only client")
	}
}

// sshHandshake runs a server with kex against a client offering clientKex, and returns the client's error.
func sshHandshake(t *testing.T, kex, clientKex []string) error {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &ssh.ServerConfig{NoClientAuth: true}
	srv.KeyExchanges = kex
	srv.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		a, err := ln.Accept()
		if err != nil {
			return
		}
		defer a.Close()
		_ = a.SetDeadline(time.Now().Add(10 * time.Second))
		if conn, _, _, err := ssh.NewServerConn(a, srv); err == nil {
			_ = conn.Close()
		}
	}()
	b, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_ = b.SetDeadline(time.Now().Add(10 * time.Second))
	cli := &ssh.ClientConfig{User: "u", HostKeyCallback: ssh.InsecureIgnoreHostKey()} //nolint:gosec // test peer
	cli.KeyExchanges = clientKex
	conn, _, _, err := ssh.NewClientConn(b, "pipe", cli)
	if err == nil {
		_ = conn.Close()
	}
	return err
}

// wireKeyExchanges is what a server configured with kex announces in its SSH_MSG_KEXINIT, read off the wire
// by a raw client: the exchanges x/crypto actually offers in this process, independent of SSHKeyExchanges.
func wireKeyExchanges(t *testing.T, kex []string) []string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &ssh.ServerConfig{NoClientAuth: true}
	srv.KeyExchanges = kex
	srv.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		a, err := ln.Accept()
		if err != nil {
			return
		}
		defer a.Close()
		_ = a.SetDeadline(time.Now().Add(10 * time.Second))
		_, _, _, _ = ssh.NewServerConn(a, srv)
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)
	if _, err := fmt.Fprint(c, "SSH-2.0-wardyn-test\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadString('\n'); err != nil { // the server's identification line
		t.Fatal(err)
	}
	var hdr [5]byte // packet_length, padding_length
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, binary.BigEndian.Uint32(hdr[:4])-1)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatal(err)
	}
	// body: msg type (20), 16-byte cookie, then the kex_algorithms name-list.
	if len(body) < 21 || body[0] != 20 {
		t.Fatalf("not a KEXINIT: % x", body[:min(len(body), 8)])
	}
	n := binary.BigEndian.Uint32(body[17:21])
	var out []string
	for _, k := range strings.Split(string(body[21:21+n]), ",") {
		if k != "ext-info-s" && k != "kex-strict-s-v00@openssh.com" { // markers, not exchanges
			out = append(out, k)
		}
	}
	return out
}

// TestSSHKeyExchangesChild runs inside the child process of TestSSHKeyExchanges_PerFIPSMode, under the
// GODEBUG the parent set, and checks the wire list against the parent's literal list.
func TestSSHKeyExchangesChild(t *testing.T) {
	want := os.Getenv("WARDYN_KEX_WANT")
	if want == "" {
		t.Skip("child of TestSSHKeyExchanges_PerFIPSMode")
	}
	wantList := strings.Split(want, ",")
	enforced := fips140.Enforced()
	if got := wireKeyExchanges(t, SSHKeyExchanges(enforced, false)); !slices.Equal(got, wantList) {
		t.Errorf("fips140 enabled=%v enforced=%v: x/crypto offers %v, want %v", fips140.Enabled(), enforced, got, wantList)
	}
	if got := SSHKeyExchanges(enforced, false); !slices.Equal(got, wantList) {
		t.Errorf("fips140 enabled=%v enforced=%v: posture list %v, want %v", fips140.Enabled(), enforced, got, wantList)
	}
}

// standardSSHKeyExchanges is what the gateway offers with Go's FIPS mode off, fixed here so the page's standard
// list is checked against it whatever mode the test process itself runs in.
var standardSSHKeyExchanges = []string{
	"mlkem768x25519-sha256", "curve25519-sha256", "curve25519-sha256@libssh.org",
	"ecdh-sha2-nistp256", "ecdh-sha2-nistp384", "ecdh-sha2-nistp521", "diffie-hellman-group14-sha256",
}

// The exchanges the gateway can negotiate, per Go FIPS mode, read off the wire in a fresh process under that
// GODEBUG: under fips140=on x/crypto registers no curve25519-sha256 and no diffie-hellman-group14-sha256
// even when configured, and under only the gateway configures the NIST curves alone.
func TestSSHKeyExchanges_PerFIPSMode(t *testing.T) {
	nist := "ecdh-sha2-nistp256,ecdh-sha2-nistp384,ecdh-sha2-nistp521"
	for _, c := range []struct{ godebug, want string }{
		{"fips140=off", strings.Join(standardSSHKeyExchanges, ",")},
		{"fips140=on", "mlkem768x25519-sha256," + nist},
		{"fips140=only", nist},
	} {
		t.Run(c.godebug, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSSHKeyExchangesChild$", "-test.count=1", "-test.v", "-test.timeout=60s")
			env := make([]string, 0, len(os.Environ())+2)
			for _, kv := range os.Environ() {
				if k := strings.SplitN(kv, "=", 2)[0]; k != "GODEBUG" && k != "WARDYN_KEX_WANT" {
					env = append(env, kv)
				}
			}
			cmd.Env = append(env, "GODEBUG="+c.godebug, "WARDYN_KEX_WANT="+c.want)
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestSSHKeyExchangesChild") {
				t.Fatalf("child under GODEBUG=%s: %v\n%s", c.godebug, err, out)
			}
		})
	}
}

// The page's SSH prose and row name the FIPS-mode lists TestSSHKeyExchanges_PerFIPSMode reads off the wire:
// the row's fips140=on clause is the hybrid and the NIST curves, its fips140=only clause the NIST curves
// alone, and the prose above the table says what each mode leaves out.
func TestPostQuantumPage_PinsTheFIPSSSHLists(t *testing.T) {
	rows, page := tableRows(t)
	row := rows["ssh-gateway"].configured
	_, afterOn, ok := strings.Cut(row, "Under GODEBUG=fips140=on:")
	if !ok {
		t.Fatalf("the ssh-gateway row has no fips140=on clause: %q", row)
	}
	on, afterOnly, ok := strings.Cut(afterOn, "Under GODEBUG=fips140=only:")
	if !ok {
		t.Fatalf("the ssh-gateway row has no fips140=only clause: %q", row)
	}
	only, _, _ := strings.Cut(afterOnly, "With the gateway off")
	if !strings.Contains(on, "`mlkem768x25519-sha256` and the three ecdh-sha2 exchanges") {
		t.Errorf("the fips140=on clause is not the hybrid and the three NIST exchanges: %q", on)
	}
	if !strings.Contains(only, "the three ecdh-sha2 exchanges only") {
		t.Errorf("the fips140=only clause is not the three NIST exchanges alone: %q", only)
	}
	for _, name := range []string{"mlkem768x25519-sha256", "curve25519-sha256", "diffie-hellman-group14-sha256"} {
		if strings.Contains(only, name) {
			t.Errorf("the fips140=only clause names %s: %q", name, only)
		}
	}
	for _, name := range []string{"curve25519-sha256", "diffie-hellman-group14-sha256"} {
		if strings.Contains(on, name) {
			t.Errorf("the fips140=on clause names %s: %q", name, on)
		}
	}
	prose := regexp.MustCompile(`- The gateway offers its configured list[^\n]*`).FindString(page)
	onProse, onlyProse, ok := strings.Cut(prose, "`GODEBUG=fips140=only`:")
	if !ok {
		t.Fatalf("the FIPS prose has no fips140=only list: %q", prose)
	}
	for _, name := range []string{"mlkem768x25519-sha256", "ecdh-sha2-nistp*"} {
		if !strings.Contains(onProse, name) {
			t.Errorf("the fips140=on prose does not name %s: %q", name, onProse)
		}
	}
	if !strings.Contains(onProse, "`GODEBUG=fips140=on`:") {
		t.Errorf("the fips140=on prose has no labelled list: %q", onProse)
	}
	names := regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(onlyProse, -1)
	if len(names) != 1 || names[0][1] != "ecdh-sha2-nistp*" {
		t.Errorf("the fips140=only prose is not the NIST exchanges alone: %q", onlyProse)
	}
}
