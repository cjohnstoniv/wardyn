// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package kek

import (
	"crypto/fips140"
	"errors"
	"fmt"
	"strings"

	"filippo.io/age"
)

// hybridKeyPrefix starts a hybrid post-quantum age secret key; an X25519 key
// starts "AGE-SECRET-KEY-1". age's own identity parser tells them apart the same way.
const hybridKeyPrefix = "AGE-SECRET-KEY-PQ-1"

// ErrAgeKeyFIPSOnly refuses the local age key under GODEBUG=fips140=only:
// both age key kinds use X25519, which that mode forbids.
var ErrAgeKeyFIPSOnly = errors.New("local KEK: the age key uses X25519, which GODEBUG=fips140=only forbids — the local key cannot run in FIPS 140-only mode; use a key service (WARDYN_KEK=transit, azurekv or awskms), alone or with a store mode, which needs no WARDYN_AGE_KEY")

// ParseAgeKey parses an age secret key of either kind: a hybrid post-quantum
// key (AGE-SECRET-KEY-PQ-1…), which GenerateAgeKey mints, or an X25519 key
// (AGE-SECRET-KEY-1…), which releases before 0.12 minted and which is still
// read. A hybrid key is refused under GODEBUG=fips140=only before age sees
// it: age retries the forbidden X25519 half forever there. On error the key
// is a plain nil, never a nil pointer that would read as a key.
func ParseAgeKey(s string) (age.Identity, error) {
	if !strings.HasPrefix(s, hybridKeyPrefix) {
		x, err := age.ParseX25519Identity(s)
		if err != nil {
			return nil, err
		}
		return x, nil
	}
	if fips140.Enforced() {
		return nil, ErrAgeKeyFIPSOnly
	}
	h, err := age.ParseHybridIdentity(s)
	if err != nil {
		return nil, err
	}
	return h, nil
}

// GenerateAgeKey mints a hybrid post-quantum age key, refused under
// GODEBUG=fips140=only as ParseAgeKey refuses one.
func GenerateAgeKey() (*age.HybridIdentity, error) {
	if fips140.Enforced() {
		return nil, ErrAgeKeyFIPSOnly
	}
	return age.GenerateHybridIdentity()
}

// AgeKeyStrings returns an age key's secret and public encodings, the two
// inputs of the local KEK (newLocal). Either kind of key is accepted.
func AgeKeyStrings(identity age.Identity) (secret, recipient string, err error) {
	switch k := identity.(type) {
	case *age.HybridIdentity:
		if k != nil {
			return k.String(), k.Recipient().String(), nil
		}
	case *age.X25519Identity:
		if k != nil {
			return k.String(), k.Recipient().String(), nil
		}
	}
	return "", "", fmt.Errorf("local KEK: the identity is %T, not an age secret key", identity)
}
