// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hoptls

import (
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
)

// fipsMode is crypto/fips140.Enabled, a var only so a test can take the FIPS branch.
var fipsMode = fips140.Enabled

// HybridGroups is the key-exchange list a Wardyn-to-Wardyn hop must negotiate: the hybrid
// post-quantum groups of crypto/tls. Under Go's FIPS mode only the two whose classical half is a NIST
// curve are used.
func HybridGroups() []tls.CurveID {
	if fipsMode() {
		return []tls.CurveID{tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}
	}
	return []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}
}

// IsHybrid reports whether id is one of the three hybrid groups, whatever the build.
func IsHybrid(id tls.CurveID) bool {
	return id == tls.X25519MLKEM768 || id == tls.SecP256r1MLKEM768 || id == tls.SecP384r1MLKEM1024
}

// GroupName is the IANA name of a negotiated key-exchange group, as crypto/tls spells it.
func GroupName(id tls.CurveID) string { return id.String() }

// ErrClassicalPeer is RequireHybrid's refusal of a peer that negotiated no hybrid group.
var ErrClassicalPeer = errors.New("tls peer refused: Wardyn-to-Wardyn links require a hybrid post-quantum key exchange")

// RequireHybrid makes cfg one end of a Wardyn-to-Wardyn hop and returns it. Both ends offer the
// hybrid groups first; the classical groups after them are offered only so a peer that has nothing
// else completes the handshake far enough to be refused by name, in VerifyConnection, before this
// side reads or writes an application byte; a classical-only client may already have sent its first
// record under classical keys, since a TLS 1.3 server runs VerifyConnection after its Finished. crypto/tls picks a hybrid whenever both ends offer one. An existing
// VerifyConnection runs after the group check.
func RequireHybrid(cfg *tls.Config) *tls.Config {
	allowed := HybridGroups()
	classical := []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}
	if fipsMode() {
		classical = classical[1:]
	}
	cfg.CurvePreferences = append(slices.Clone(allowed), classical...)
	next := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if !slices.Contains(allowed, cs.CurveID) {
			return fmt.Errorf("%w: the peer negotiated %s", ErrClassicalPeer, GroupName(cs.CurveID))
		}
		if next != nil {
			return next(cs)
		}
		return nil
	}
	return cfg
}
