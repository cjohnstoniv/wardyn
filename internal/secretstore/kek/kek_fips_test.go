// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// An external test package: secretstoretest imports secretstore, which imports
// kek, so an in-package test importing it is an import cycle.
package kek_test

import (
	"crypto/fips140"
	"errors"
	"os"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

// TestNewLocal_RefusesUnderFIPSOnly: GODEBUG=fips140=only forbids X25519, and
// age swallows that error, leaving every identity with the same empty
// recipient. NewLocal must refuse rather than give every age key one kek_id.
func TestNewLocal_RefusesUnderFIPSOnly(t *testing.T) {
	if !secretstoretest.UnderFIPSOnly(t) {
		return
	}
	for range 2 {
		//lint:ignore SA1019 an X25519 key minted before hybrid keys must be refused here too
		id, err := age.GenerateX25519Identity()
		if err != nil {
			t.Fatal(err)
		}
		l, err := kek.NewLocal(id)
		if err == nil {
			t.Fatalf("NewLocal derived %s under fips140=only", l.ID())
		}
		if !strings.Contains(err.Error(), "WARDYN_KEK=transit") {
			t.Fatalf("the refusal does not name the FIPS-only way out: %v", err)
		}
	}
}

// hybridKeyEnv carries a hybrid key minted in the parent into the
// fips140=only child, which cannot mint one.
const hybridKeyEnv = "WARDYN_TEST_FIPS_HYBRID_AGE_KEY"

// TestAgeKey_RefusedUnderFIPSOnly: under GODEBUG=fips140=only age retries a
// hybrid key's forbidden X25519 half forever, so reading or minting one must
// be refused before age is asked, by name, instead of hanging the boot.
func TestAgeKey_RefusedUnderFIPSOnly(t *testing.T) {
	if !fips140.Enforced() {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(hybridKeyEnv, id.String())
	}
	if !secretstoretest.UnderFIPSOnly(t) {
		return
	}
	if _, err := kek.ParseAgeKey(os.Getenv(hybridKeyEnv)); !errors.Is(err, kek.ErrAgeKeyFIPSOnly) {
		t.Fatalf("ParseAgeKey(hybrid) under fips140=only = %v, want the FIPS-only refusal", err)
	}
	if _, err := kek.GenerateAgeKey(); !errors.Is(err, kek.ErrAgeKeyFIPSOnly) {
		t.Fatalf("GenerateAgeKey under fips140=only = %v, want the FIPS-only refusal", err)
	}
	if !strings.Contains(kek.ErrAgeKeyFIPSOnly.Error(), "WARDYN_KEK=transit") {
		t.Fatalf("the refusal does not name the FIPS-only way out: %v", kek.ErrAgeKeyFIPSOnly)
	}
}
