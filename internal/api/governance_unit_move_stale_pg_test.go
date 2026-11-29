// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A held profile move is judged again at its approval against the chain it leaves.
//
// Guarded by WARDYN_TEST_PG (throwawayPGPool): skipped cleanly when unset, must PASS when set.

import (
	"context"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// TestPG_GovernanceChanges_HeldMoveGoesStaleWhenTheOldParentTightens: a profile moved up from one parent to a
// wider one is held; a limit the parent it leaves gains while the move waits makes the approval stale, and the
// profile stays where it was.
func TestPG_GovernanceChanges_HeldMoveGoesStaleWhenTheOldParentTightens(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	wide := treeChild(t, e, uaUnitBody("mv-wide", store.DefaultUnitID, uaDomains("pypi.org", "github.com", "npmjs.org"), nil))
	old := treeChild(t, e, uaUnitBody("mv-old", wide.ID, uaDomains("pypi.org", "github.com"), nil))
	moving := treeChild(t, e, uaUnitBody("mv-moving", old.ID, map[string]any{}, nil))

	// Moving up to the wide parent widens the profile's walls, so it is held.
	ch := e.pending(e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+moving.ID.String(),
		uaUnitBody("mv-moving", wide.ID, map[string]any{}, nil)))

	// The parent it leaves loses an allowed domain while the move waits: a direct store write, so the moving
	// profile's own row is untouched. A composed profile's authority is its overlay alone; its raw ceiling
	// stays empty (governance_units_composed_has_no_raw_ceiling).
	if _, err := e.pool.Exec(ctx, `UPDATE governance_units
		SET overlay = '{"allowed_domains":["pypi.org"]}'::jsonb
		WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}

	w := e.call(e.bob, http.MethodPost, approvePath(ch.ID), "")
	if w.Code != http.StatusConflict || wireReason(t, w) != reasonGovernanceChangeStale {
		t.Fatalf("approving the move after the parent it leaves tightened = %d %s, want 409 %s", w.Code, w.Body, reasonGovernanceChangeStale)
	}
	if p := e.profile(moving.ID).ParentID; p == nil || *p != old.ID {
		t.Errorf("the stale approval moved the profile to %v, want it still under %s", p, old.ID)
	}
}
