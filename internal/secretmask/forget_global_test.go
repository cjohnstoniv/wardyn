// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ForgetGlobal drops a credential's current values at once, with no grace and no sweep, and leaves every other
// credential's values masked, the same bytes under another name included. With a Backend, a credential with an
// owner is refused and stays masked.
func TestForgetGlobal_DropsAtOnceAndOnlyThatCredential(t *testing.T) {
	r := NewRegistry()
	const refused, other, shared = "refused-value-0001-aaaa", "other-value-0002-bbbb", "shared-value-0003-cccc"
	if err := r.AddGlobal(0, "", "refused", time.Now(), []byte(refused), []byte(shared)); err != nil {
		t.Fatal(err)
	}
	if err := r.AddGlobal(0, "", "kept", time.Now(), []byte(other), []byte(shared)); err != nil {
		t.Fatal(err)
	}
	masked := func(v string) bool {
		return !bytes.Contains(r.Masker(uuid.New()).Mask([]byte("x "+v+" y")), []byte(v))
	}
	if err := r.ForgetGlobal("", "refused"); err != nil {
		t.Fatal(err)
	}
	if masked(refused) {
		t.Fatal("a forgotten value is still masked; it must go at once, not through the grace")
	}
	if !masked(other) || !masked(shared) {
		t.Fatalf("forgetting one credential let go of another's: other %v, shared %v", masked(other), masked(shared))
	}

	b := NewRegistry()
	b.SetBackend(&fakeBackend{reg: b})
	if err := b.AddGlobal(0, "alice", "cred", time.Now(), []byte(refused)); err != nil {
		t.Fatal(err)
	}
	if err := b.ForgetGlobal("alice", "cred"); err == nil {
		t.Fatal("forgetting a committed credential's values was not refused")
	}
}
