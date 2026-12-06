// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// A cast's revision changes whenever any part is saved again, whatever its length, and when a part is added; a store
// with no revisions says so.
func TestJoinedRevision_ChangesWithAnySaveOfAnyPart(t *testing.T) {
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.NewString()
	rev := func() string {
		t.Helper()
		r, ok, err := recording.JoinedRevision(t.Context(), s, run)
		if err != nil || !ok {
			t.Fatalf("JoinedRevision = %q, %v, %v", r, ok, err)
		}
		return r
	}
	if _, _, err := recording.JoinedRevision(t.Context(), s, run); err == nil {
		t.Fatal("a run with no cast has a revision")
	}
	if err := s.SaveCast(t.Context(), run, strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	r1 := rev()
	if r := rev(); r != r1 {
		t.Fatalf("an unchanged cast changed revision: %q then %q", r1, r)
	}
	if err := s.SaveCast(t.Context(), run, strings.NewReader("other")); err != nil { // the same length
		t.Fatal(err)
	}
	r2 := rev()
	if r2 == r1 {
		t.Fatal("a cast saved again with the same length kept its revision")
	}
	if err := s.SaveCastNamed(t.Context(), run, recording.PartSuffix(2), strings.NewReader("more")); err != nil {
		t.Fatal(err)
	}
	r3 := rev()
	if r3 == r2 {
		t.Fatal("a part added kept the revision")
	}
	if err := s.SaveCastNamed(t.Context(), run, recording.PartSuffix(2), strings.NewReader("MORE")); err != nil {
		t.Fatal(err)
	}
	if rev() == r3 {
		t.Fatal("a later part saved again kept the revision")
	}
	if _, ok, err := recording.JoinedRevision(t.Context(), keepOnly{}, run); ok || err != nil {
		t.Fatalf("a store with no revisions answered %v, %v", ok, err)
	}
}
