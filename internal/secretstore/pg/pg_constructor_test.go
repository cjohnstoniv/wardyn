// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"context"
	"strings"
	"testing"

	"filippo.io/age"
)

// mustX25519 mints an X25519 age key: the only kind releases before hybrid
// keys minted, and the kind every pre-envelope (v0) row was sealed to.
func mustX25519(t *testing.T) *age.X25519Identity {
	t.Helper()
	//lint:ignore SA1019 v0 rows and keys from earlier releases are X25519; their read path is under test
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate X25519 identity: %v", err)
	}
	return id
}

// New must accept either kind of age key: a hybrid one, which wardynd mints,
// and an X25519 one, which earlier releases minted. An anonymous interface
// asserting the wrong Recipient() return type can never match, and breaks
// wardynd boot.
func TestNew_AcceptsX25519Identity(t *testing.T) {
	hybrid, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatalf("generate identity: %v", err)
	}
	if _, err := New(nil, hybrid); err != nil {
		t.Fatalf("New rejected a valid hybrid identity: %v", err)
	}
	id := mustX25519(t)
	s, err := New(nil, id)
	if err != nil {
		t.Fatalf("New rejected a valid X25519 identity: %v", err)
	}
	if !strings.HasPrefix(s.kek.ID(), "local/cred:") {
		t.Fatalf("kek_id %q is not a local KEK", s.kek.ID())
	}
	// Seal/open round trip exercises the derived KEK without a DB.
	ctx := context.Background()
	wrapped, ct, err := seal(ctx, s.kek, "", "n", []byte("hello"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	pt, err := s.open(ctx, envelope{name: "n", version: encVersion, kekID: s.kek.ID(), wrapped: wrapped, ct: ct})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(pt) != "hello" {
		t.Fatalf("roundtrip mismatch: %q", pt)
	}
}
