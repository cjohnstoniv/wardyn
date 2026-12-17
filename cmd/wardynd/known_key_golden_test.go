// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// TestKnownPublicAgeKey_Golden pins what the first published key derives, so an
// age upgrade that changed the recipient string or the key text cannot silently
// change which store ids and wraps a deployment still on this key sees.
//
// The KEK's bytes are private to the kek package, so they are derived here
// again with the documented HKDF-SHA256 (IKM = the key's text, empty salt,
// info "wardyn/kek/v1"); the id comes from kek.NewLocal itself.
func TestKnownPublicAgeKey_Golden(t *testing.T) {
	const (
		wantRecipient = "age1u9l5d55ml0jm243m4n474my7rh6c6dhmcgh6zacu3xlxd5pfpuysfwn5ch"
		wantID        = "local:1a4a9d06bf05da93"
		wantKEK       = "0e725e2ef806899e08602d99c4bc55338d6383215bfad0f2748fa81a6e5c7e1b"
	)
	id, err := kek.ParseAgeKey(knownPublicAgeKeys[0])
	if err != nil {
		t.Fatal(err)
	}
	secret, recipient, err := kek.AgeKeyStrings(id)
	if err != nil {
		t.Fatal(err)
	}
	if recipient != wantRecipient {
		t.Errorf("recipient = %s, want %s", recipient, wantRecipient)
	}
	l, err := kek.NewLocal(id)
	if err != nil {
		t.Fatal(err)
	}
	if l.ID() != wantID {
		t.Errorf("kek_id = %s, want %s", l.ID(), wantID)
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "wardyn/kek/v1", kek.DEKSize)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(key); got != wantKEK {
		t.Errorf("KEK = %s, want %s", got, wantKEK)
	}
}
