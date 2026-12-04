// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/fips140"
	"os"
	"strings"
	"testing"
)

func TestValidateSSHProxyCommand(t *testing.T) {
	const good = "openssl s_client -quiet -verify_return_error -verify_hostname %h -connect %h:443 -servername %h"
	for _, ok := range []string{"", good, strings.Repeat("a", 512)} {
		if err := validateSSHProxyCommand(ok); err != nil {
			t.Fatalf("%d-byte value refused: %v", len(ok), err)
		}
	}
	for _, tc := range []struct{ name, value, want string }{
		{"control character", good + "\x1b[2J", "control character"},
		{"newline", good + "\nLocalCommand id", "newline"},
		{"single quote", good + "'; id; '", "single quote"},
		{"over 512 bytes", strings.Repeat("a", 513), "over 512 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSSHProxyCommand(tc.value)
			if err == nil {
				t.Fatal("want refused, got accepted")
			}
			for _, part := range []string{"-ssh-proxy-command", "WARDYN_SSH_PROXY_COMMAND", tc.want} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q does not mention %q", err, part)
				}
			}
		})
	}
}

func TestSSHMaxSessionsPerRunBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_MAX_SESSIONS_PER_RUN")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}

	resetFlags(t)
	if got := *parseBootFlags().sshMaxSessionsPerRun; got != 8 {
		t.Fatalf("default = %d, want 8", got)
	}
	t.Setenv("WARDYN_SSH_MAX_SESSIONS_PER_RUN", "8")
	resetFlags(t)
	if got := *parseBootFlags().sshMaxSessionsPerRun; got != 8 {
		t.Fatalf("env 8 = %d", got)
	}
	for _, ok := range []int{1, 4, 64} {
		if err := validateSSHMaxSessionsPerRun(ok); err != nil {
			t.Errorf("%d refused: %v", ok, err)
		}
	}
	for _, bad := range []int{0, -1, 65, 1000} {
		err := validateSSHMaxSessionsPerRun(bad)
		if err == nil || !strings.Contains(err.Error(), "WARDYN_SSH_MAX_SESSIONS_PER_RUN") {
			t.Errorf("%d: error = %v, want one naming WARDYN_SSH_MAX_SESSIONS_PER_RUN", bad, err)
		}
	}
	t.Setenv("WARDYN_SSH_MAX_SESSIONS_PER_RUN", "0")
	resetFlags(t)
	if err := validateBootPosture(parseBootFlags(), tlsPosture{}); err == nil ||
		!strings.Contains(err.Error(), "WARDYN_SSH_MAX_SESSIONS_PER_RUN") {
		t.Errorf("boot with 0 = %v, want a refusal naming the variable", err)
	}
}

// The SSH gateway's connection bounds: the defaults, the handshake total settable by WARDYN_SSH_MAX_HANDSHAKES,
// and a handshake total below 1 refused at boot, naming the variable.
func TestSSHGatewayBoundsBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_MAX_HANDSHAKES")
	ensureUnset(t, "WARDYN_SSH_MAX_CONNECTIONS")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}

	resetFlags(t)
	f := parseBootFlags()
	if *f.sshMaxConns != 256 || *f.sshMaxHandshakes != 64 {
		t.Fatalf("defaults = %d connections, %d handshakes, want 256 and 64", *f.sshMaxConns, *f.sshMaxHandshakes)
	}
	t.Setenv("WARDYN_SSH_MAX_HANDSHAKES", "128")
	resetFlags(t)
	if got := *parseBootFlags().sshMaxHandshakes; got != 128 {
		t.Fatalf("env 128 = %d", got)
	}
	t.Setenv("WARDYN_SSH_MAX_HANDSHAKES", "0")
	resetFlags(t)
	if err := validatePositiveBounds(parseBootFlags()); err == nil || !strings.Contains(err.Error(), "WARDYN_SSH_MAX_HANDSHAKES") {
		t.Errorf("a handshake total of 0 = %v, want a refusal naming the variable", err)
	}
}

// WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL: unset is 0 (the gateway picks its default), a positive
// value is taken as is, and a negative one refuses to boot, naming the variable.
func TestSSHMaxConnectionsPerPrincipalBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}

	resetFlags(t)
	if got := *parseBootFlags().sshPerPrincipal; got != 0 {
		t.Fatalf("default = %d, want 0 (unset)", got)
	}
	t.Setenv("WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL", "20")
	resetFlags(t)
	f := parseBootFlags()
	if got := *f.sshPerPrincipal; got != 20 || validateSSHPerPrincipal(f) != nil {
		t.Fatalf("env 20 = %d (%v)", got, validateSSHPerPrincipal(f))
	}
	t.Setenv("WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL", "-1")
	resetFlags(t)
	if err := validateSSHPerPrincipal(parseBootFlags()); err == nil || !strings.Contains(err.Error(), "WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL") {
		t.Errorf("-1 = %v, want a refusal naming the variable", err)
	}
}

// WARDYN_SSH_CHANNELS: unset is nil (every kind served, as before), a list of the four names is taken as
// listed, and an unknown name, an empty item or a blank value refuses boot, naming the variable.
func TestSSHChannelsBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_CHANNELS")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}

	resetFlags(t)
	f := parseBootFlags()
	if err := validateBootPosture(f, tlsPosture{}); err != nil && strings.Contains(err.Error(), "WARDYN_SSH_CHANNELS") {
		t.Fatalf("unset refused: %v", err)
	}
	if got := sshChannelSet(f.sshChannels); got != nil {
		t.Fatalf("unset = %v, want nil (every kind served)", got)
	}

	for _, tc := range []struct {
		value string
		want  []string
	}{
		{"exec", []string{"exec"}},
		{"shell,exec,sftp,forward", []string{"exec", "forward", "sftp", "shell"}},
		{" sftp , forward ", []string{"forward", "sftp"}},
	} {
		got, err := parseSSHChannels(tc.value)
		if err != nil || len(got) != len(tc.want) {
			t.Fatalf("%q = %v (%v), want %v", tc.value, got, err, tc.want)
		}
		for _, k := range tc.want {
			if !got[k] {
				t.Errorf("%q: %q missing from %v", tc.value, k, got)
			}
		}
	}

	for _, tc := range []struct{ value, want string }{
		{"exec,ssh", `unknown channel "ssh" (want shell, exec, sftp or forward)`},
		{"Exec", `unknown channel "Exec" (want shell, exec, sftp or forward)`},
		{"sync", `unknown channel "sync" (want shell, exec, sftp or forward)`},
		{"exec,,sftp", `unknown channel "" (want shell, exec, sftp or forward)`},
		{",", `unknown channel ""`},
		{"  ", "empty list"},
	} {
		t.Setenv("WARDYN_SSH_CHANNELS", tc.value)
		resetFlags(t)
		err := validateBootPosture(parseBootFlags(), tlsPosture{})
		if err == nil || !strings.Contains(err.Error(), "WARDYN_SSH_CHANNELS: "+tc.want) {
			t.Errorf("%q: boot = %v, want a refusal containing %q", tc.value, err, tc.want)
		}
	}
}

// TestSSHTicketsBoot: WARDYN_SSH_TICKETS needs the SSH gateway on. On with no WARDYN_SSH_LISTEN refuses to start with
// the sentence; off boots, and on with the gateway on boots.
func TestSSHTicketsBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_TICKETS")
	ensureUnset(t, "WARDYN_SSH_LISTEN")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}
	const refusal = "refusing to start: WARDYN_SSH_TICKETS needs the SSH gateway on (WARDYN_SSH_LISTEN)"
	for _, tc := range []struct {
		tickets, listen string
		refused         bool
	}{
		{"on", "", true},
		{"", "", false},
		{"off", ":2222", false},
		{"on", ":2222", false},
	} {
		t.Setenv("WARDYN_SSH_TICKETS", tc.tickets)
		t.Setenv("WARDYN_SSH_LISTEN", tc.listen)
		resetFlags(t)
		err := validateBootPosture(parseBootFlags(), tlsPosture{})
		if got := err != nil && strings.Contains(err.Error(), refusal); got != tc.refused {
			t.Errorf("tickets %q listen %q: boot = %v, want refused %v", tc.tickets, tc.listen, err, tc.refused)
		}
	}
}

// TestSSHPostQuantumBoot: WARDYN_SSH_POST_QUANTUM takes report or require (require only off a FIPS build,
// pqposture.CheckSSHMode); any other value refuses to start with its name.
func TestSSHPostQuantumBoot(t *testing.T) {
	ensureUnset(t, "WARDYN_SSH_POST_QUANTUM")
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"wardynd-test"}
	for v, refused := range map[string]bool{"": false, "report": false, "require": fips140.Enabled(), "only": true} {
		t.Setenv("WARDYN_SSH_POST_QUANTUM", v)
		resetFlags(t)
		err := validateBootPosture(parseBootFlags(), tlsPosture{})
		if got := err != nil && strings.Contains(err.Error(), "WARDYN_SSH_POST_QUANTUM"); got != refused {
			t.Errorf("WARDYN_SSH_POST_QUANTUM=%q: boot = %v, want refused %v", v, err, refused)
		}
	}
}
