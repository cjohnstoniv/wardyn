// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration test for AddCapabilityAllow. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// AddCapabilityAllow writes a new allow and keeps an existing one, and refuses, writing nothing, where a deny holds
// the key; UpsertCapabilityGrant still flips it.
func TestPG_AddCapabilityAllow_NeverLiftsADeny(t *testing.T) {
	st := store.NewPG(runsPGPoolIsolated(t))
	ctx := context.Background()
	g := func(subject string, effect types.CapabilityEffect) types.CapabilityGrant {
		return types.CapabilityGrant{SubjectType: types.CapabilitySubjectUser, Subject: subject, Capability: "model_provider", Value: "corp", Effect: effect, CreatedBy: "admin"}
	}
	if _, err := st.AddCapabilityAllow(ctx, g("new@corp.example", types.CapabilityAllow)); err != nil {
		t.Fatalf("a new allow: %v", err)
	}
	if _, err := st.AddCapabilityAllow(ctx, g("new@corp.example", types.CapabilityAllow)); err != nil {
		t.Fatalf("the same allow again: %v", err)
	}
	denied, err := st.UpsertCapabilityGrant(ctx, g("walled@corp.example", types.CapabilityDeny))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddCapabilityAllow(ctx, g("walled@corp.example", types.CapabilityAllow)); !errors.Is(err, store.ErrCapabilityDenyHeld) {
		t.Fatalf("an allow over a deny: err = %v, want ErrCapabilityDenyHeld", err)
	}
	grants, err := st.ListCapabilityGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, cur := range grants {
		if cur.ID == denied.ID && cur.Effect != types.CapabilityDeny {
			t.Fatalf("the deny was lifted: %+v", cur)
		}
	}
	if _, err := st.AddCapabilityAllow(ctx, g("x@corp.example", types.CapabilityDeny)); err == nil {
		t.Error("a deny was written through the allow-only add")
	}
	if flipped, err := st.UpsertCapabilityGrant(ctx, g("walled@corp.example", types.CapabilityAllow)); err != nil || flipped.Effect != types.CapabilityAllow {
		t.Fatalf("the Permissions write's flip: %+v, %v", flipped, err)
	}
}
