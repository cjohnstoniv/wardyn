// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// The Postgres store's revision changes with any committed write of any part, whatever its length, and is a fixed-width
// digest.
func TestPGStore_JoinedRevisionChangesWithAnyWrite(t *testing.T) {
	s := recording.NewPGStore(pgPool(t))
	run := uuid.NewString()
	rev := func() string {
		t.Helper()
		r, ok, err := recording.JoinedRevision(t.Context(), s, run)
		if err != nil || !ok || len(r) != 64 {
			t.Fatalf("JoinedRevision = %q, %v, %v, want a 64-character digest", r, ok, err)
		}
		return r
	}
	if _, _, err := recording.JoinedRevision(t.Context(), s, run); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("a run with no cast: %v, want ErrNotFound", err)
	}
	// Parts without their bare cast are never played, so they have no revision.
	if err := s.SaveCastNamed(t.Context(), run, recording.PartSuffix(2), strings.NewReader("orphan")); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := recording.JoinedRevision(t.Context(), s, run); ok || !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("a run with parts and no bare cast: ok %v, err %v, want ErrNotFound", ok, err)
	}
	if err := s.SaveCast(t.Context(), run, strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	r1 := rev()
	if rev() != r1 {
		t.Fatal("an unchanged cast changed revision")
	}
	if err := s.SaveCast(t.Context(), run, strings.NewReader("other")); err != nil { // the same length
		t.Fatal(err)
	}
	r2 := rev()
	if r2 == r1 {
		t.Fatal("a cast written again with the same length kept its revision")
	}
	if err := s.SaveCastNamed(t.Context(), run, recording.PartSuffix(3), strings.NewReader("more")); err != nil {
		t.Fatal(err)
	}
	r3 := rev()
	if r3 == r2 {
		t.Fatal("a part added kept the revision")
	}
	if err := s.SaveCastNamed(t.Context(), run, recording.PartSuffix(3), strings.NewReader("MORE")); err != nil {
		t.Fatal(err)
	}
	if rev() == r3 {
		t.Fatal("a later part written again kept the revision")
	}
}
