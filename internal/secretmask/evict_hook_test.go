// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import (
	"testing"

	"github.com/google/uuid"
)

// TestOnDrop_TellsAfterTheValuesAreGone: the hook runs once per Evict, after the run's values have left, and a
// nil hook removes it.
func TestOnDrop_TellsAfterTheValuesAreGone(t *testing.T) {
	r := NewRegistry()
	id := uuid.New()
	if err := r.Add(id, []byte("evict-hook-secret-01")); err != nil {
		t.Fatal(err)
	}
	var told []uuid.UUID
	var heldWhenTold bool
	r.OnDrop(func(run uuid.UUID) {
		told = append(told, run)
		heldWhenTold = len(r.Snapshot(run)) > 0
	})
	r.Evict(id)
	if len(told) != 1 || told[0] != id || heldWhenTold {
		t.Fatalf("hook told %v (values still held: %v), want once for %s with the values gone", told, heldWhenTold, id)
	}
	r.OnDrop(nil)
	r.Evict(id)
	if len(told) != 1 {
		t.Fatalf("a removed hook ran: %v", told)
	}
}

// TestJSONVariantMaskers_ReadsOnlyWhatTheRegistryHolds: every id the registry holds is returned with its variant
// masker and generation, an id that was evicted is not, and the read creates no entry for one that has left.
func TestJSONVariantMaskers_ReadsOnlyWhatTheRegistryHolds(t *testing.T) {
	r := NewRegistry()
	a, b := uuid.New(), uuid.New()
	_ = r.Add(a, []byte(`a "quoted" secret value`))
	_ = r.Add(b, []byte("b-plain-secret-value-1"))
	got := map[uuid.UUID]KeyedMasker{}
	for _, k := range r.JSONVariantMaskers() {
		got[k.ID] = k
	}
	if len(got) != 2 || len(got[a].Secrets()) < 2 || got[a].Gen == 0 {
		t.Fatalf("returned %d ids, want a and b, with a's JSON-escaped variant: %+v", len(got), got)
	}
	r.Evict(a)
	again := r.JSONVariantMaskers()
	if len(again) != 1 || again[0].ID != b {
		t.Fatalf("after evicting a, returned %v, want b only", again)
	}
	for _, id := range r.RunIDs() {
		if id == a {
			t.Fatal("the read brought an evicted id back into the registry")
		}
	}
	if again[0].Gen != got[b].Gen {
		t.Fatalf("b's generation moved from %d to %d with nothing registered for it", got[b].Gen, again[0].Gen)
	}
}

// TestOnDrop_TellsOfDroppedValues: a dropped per-run value tells the hook with its run, after the value has left.
func TestOnDrop_TellsOfDroppedValues(t *testing.T) {
	r := NewRegistry()
	id := uuid.New()
	v := []byte("drop-hook-secret-value-01")
	_ = r.Add(id, v)
	var told []uuid.UUID
	var held bool
	r.OnDrop(func(run uuid.UUID) {
		told = append(told, run)
		held = len(r.Snapshot(run)) > 0
	})
	r.DropRunValue(id, v)
	if len(told) != 1 || told[0] != id || held {
		t.Fatalf("hook told %v (value still held: %v), want once for %s with the value gone", told, held, id)
	}
}
