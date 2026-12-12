// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

type freezerOnly struct{}

func (freezerOnly) FreezeSandbox(context.Context, string) error { return nil }
func (freezerOnly) ThawSandbox(context.Context, string) error   { return nil }

// TestFreezeOf: a substrate that can freeze advertises a copy of its verified map; one that cannot, and a nil
// substrate, advertise none.
func TestFreezeOf(t *testing.T) {
	verified := map[types.ConfinementClass]bool{types.CC1: true}
	got := FreezeOf(freezerOnly{}, verified)
	if !got[types.CC1] || len(got) != 1 {
		t.Fatalf("FreezeOf(a Freezer) = %v, want %v", got, verified)
	}
	got[types.CC2] = true
	if verified[types.CC2] {
		t.Error("FreezeOf returned the caller's own map, not a copy")
	}
	if got := FreezeOf(struct{}{}, verified); got != nil {
		t.Errorf("FreezeOf(a non-Freezer) = %v, want nil", got)
	}
	if got := FreezeOf(nil, verified); got != nil {
		t.Errorf("FreezeOf(nil) = %v, want nil", got)
	}
}
