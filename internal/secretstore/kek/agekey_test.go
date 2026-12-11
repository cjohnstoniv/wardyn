// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package kek

import (
	"strings"
	"testing"

	"filippo.io/age"
)

// TestGenerateAgeKey_MintsAHybridKey: the key wardynd mints is the hybrid
// post-quantum kind, and ParseAgeKey reads it back as that kind.
func TestGenerateAgeKey_MintsAHybridKey(t *testing.T) {
	id, err := GenerateAgeKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id.String(), "AGE-SECRET-KEY-PQ-1") || !strings.HasPrefix(id.Recipient().String(), "age1pq1") {
		t.Fatalf("minted %q, not a hybrid key", id.Recipient())
	}
	got, err := ParseAgeKey(id.String())
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := got.(*age.HybridIdentity); !ok || h.String() != id.String() {
		t.Fatalf("ParseAgeKey read a minted key back as %T", got)
	}
}

// TestParseAgeKey_ReadsBothKinds: an X25519 key, the only kind earlier
// releases minted, is still read as one; a malformed key is refused without
// echoing it back.
func TestParseAgeKey_ReadsBothKinds(t *testing.T) {
	//lint:ignore SA1019 a key minted before hybrid keys is X25519 and must still be read
	x, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseAgeKey(x.String())
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := got.(*age.X25519Identity); !ok || k.String() != x.String() {
		t.Fatalf("ParseAgeKey read an X25519 key as %T", got)
	}
	for _, bad := range []string{"AGE-SECRET-KEY-PQ-1NOTAKEYATALL", "AGE-SECRET-KEY-1NOTAKEYATALL", "age1notasecret", ""} {
		if _, err := ParseAgeKey(bad); err == nil || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Errorf("ParseAgeKey(%q) = %v, want a refusal that does not echo the key", bad, err)
		}
	}
}

// TestAgeKeyStrings_RefusesWhatIsNotAKey: a nil key or a recipient is not a
// secret key the local KEK can derive from.
func TestAgeKeyStrings_RefusesWhatIsNotAKey(t *testing.T) {
	h, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var none *age.HybridIdentity
	for _, id := range []age.Identity{nil, none} {
		if _, _, err := AgeKeyStrings(id); err == nil {
			t.Errorf("AgeKeyStrings(%T) derived strings from no key", id)
		}
	}
	if _, err := NewLocal(none); err == nil {
		t.Error("NewLocal derived a KEK from a nil key")
	}
	if s, r, err := AgeKeyStrings(h); err != nil || s != h.String() || r != h.Recipient().String() {
		t.Errorf("AgeKeyStrings(hybrid) = %q, %q, %v", s, r, err)
	}
}
