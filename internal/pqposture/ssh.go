// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package pqposture is the post-quantum posture of every link Wardyn terminates: the key exchanges each
// one is configured with, where its negotiated group is observed, and what authenticates it. The SSH
// gateway's key-exchange list and the posture endpoint both read it, so the two cannot drift.
package pqposture

import (
	"errors"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// SSH gateway modes (WARDYN_SSH_POST_QUANTUM).
const (
	SSHReport  = "report"
	SSHRequire = "require"
)

// SSHKeyExchanges is the SSH gateway's key-exchange list as x/crypto offers it, mlkem768x25519-sha256 first.
// fipsEnforced is crypto/fips140.Enforced(): under GODEBUG=fips140=only x/crypto's X25519 step returns an
// error rather than falling back, so a client that picked either X25519 exchange would fail its handshake;
// both are left out and the NIST curves remain. require offers the hybrid alone; CheckSSHMode refuses it
// on a FIPS build before the list is built. The configured list then goes through x/crypto's own filter
// (ssh.Config.SetDefaults), so the list is what this process offers: under GODEBUG=fips140=on or only
// x/crypto registers no curve25519-sha256 and no diffie-hellman-group14-sha256, and outside FIPS mode it
// adds curve25519-sha256@libssh.org beside curve25519-sha256.
func SSHKeyExchanges(fipsEnforced, require bool) []string {
	cfg := ssh.Config{KeyExchanges: configuredKeyExchanges(fipsEnforced, require)}
	cfg.SetDefaults()
	return cfg.KeyExchanges
}

// configuredKeyExchanges is the list Wardyn asks x/crypto to offer, before x/crypto filters it.
func configuredKeyExchanges(fipsEnforced, require bool) []string {
	if require {
		return []string{ssh.KeyExchangeMLKEM768X25519}
	}
	nist := []string{ssh.KeyExchangeECDHP256, ssh.KeyExchangeECDHP384, ssh.KeyExchangeECDHP521}
	if fipsEnforced {
		return nist
	}
	out := append([]string{ssh.KeyExchangeMLKEM768X25519, ssh.KeyExchangeCurve25519}, nist...)
	return append(out, ssh.KeyExchangeDH14SHA256)
}

// ErrSSHRequireOnFIPS is CheckSSHMode's refusal of require on a FIPS build.
var ErrSSHRequireOnFIPS = errors.New("WARDYN_SSH_POST_QUANTUM=require cannot run on a FIPS build: its only key exchange, " +
	"mlkem768x25519-sha256, has an X25519 half, which FIPS mode does not approve; unset it or set report")

// CheckSSHMode is the boot check of WARDYN_SSH_POST_QUANTUM. fipsEnabled is crypto/fips140.Enabled().
func CheckSSHMode(mode string, fipsEnabled bool) error {
	switch mode {
	case "", SSHReport:
		return nil
	case SSHRequire:
		if fipsEnabled {
			return ErrSSHRequireOnFIPS
		}
		return nil
	default:
		return fmt.Errorf("WARDYN_SSH_POST_QUANTUM=%q: want report or require", mode)
	}
}
