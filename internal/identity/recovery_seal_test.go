// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
)

// TestRecoverySeal_OpensOnlyForItsKeyRunAndLineage: a sealed recovery answer opens with the same key, run, presented
// jti and successor jti, and with nothing else, so another party, another run or a token past the successor gets
// nothing from it.
func TestRecoverySeal_OpensOnlyForItsKeyRunAndLineage(t *testing.T) {
	key, ok := ParseRecoveryKey(NewRecoveryKey())
	if !ok {
		t.Fatal("a drawn recovery key does not parse")
	}
	other, _ := ParseRecoveryKey(NewRecoveryKey())
	run, answer := uuid.New(), []byte(`{"token":"t","expires_at":"2026-12-02T00:00:00Z"}`)
	sealed, err := SealRecovery(key, run, "jti-old", "jti-new", answer)
	if err != nil {
		t.Fatalf("SealRecovery: %v", err)
	}
	if bytes.Contains(sealed, answer) {
		t.Fatal("the seal carries its answer in the clear")
	}
	got, err := OpenRecovery(key, sealed, run, "jti-old", "jti-new")
	if err != nil || !bytes.Equal(got, answer) {
		t.Fatalf("OpenRecovery = %q, %v; want the sealed answer", got, err)
	}
	for name, open := range map[string]func() ([]byte, error){
		"another key":       func() ([]byte, error) { return OpenRecovery(other, sealed, run, "jti-old", "jti-new") },
		"another run":       func() ([]byte, error) { return OpenRecovery(key, sealed, uuid.New(), "jti-old", "jti-new") },
		"another presented": func() ([]byte, error) { return OpenRecovery(key, sealed, run, "jti-other", "jti-new") },
		"a later successor": func() ([]byte, error) { return OpenRecovery(key, sealed, run, "jti-old", "jti-later") },
		"a flipped byte": func() ([]byte, error) {
			b := bytes.Clone(sealed)
			b[len(b)-1] ^= 1
			return OpenRecovery(key, b, run, "jti-old", "jti-new")
		},
	} {
		if got, err := open(); err == nil || got != nil {
			t.Errorf("%s opened the seal: %q", name, got)
		}
	}
}

// TestParseRecoveryKey_TakesOnlyFullKeys: a header value is a key only when it is base64url of exactly
// RecoveryKeySize bytes.
func TestParseRecoveryKey_TakesOnlyFullKeys(t *testing.T) {
	for _, v := range []string{"", "not base64!", "AAAA", NewRecoveryKey() + "AA", NewRecoveryKey() + "="} {
		if _, ok := ParseRecoveryKey(v); ok {
			t.Errorf("ParseRecoveryKey(%q) took it as a key", v)
		}
	}
}
