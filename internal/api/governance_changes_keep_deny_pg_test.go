// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// keep_deny under four-eyes, against a real Postgres. Guarded by WARDYN_TEST_PG (throwawayPGPool): skipped cleanly
// when unset, must PASS when set.

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An "Available to" add (keep_deny) that would be held is refused, not held, where a deny already holds the key;
// one held over no row goes stale when a deny is written before the approval, and applies nothing. Without
// keep_deny the held flip is unchanged (TestPG_GovernanceChanges_GrantUpsertAndDeleteAreHeld).
func TestPG_GovernanceChanges_KeepDenyNeverLiftsADenyThroughAHold(t *testing.T) {
	e := newGovEnv(t)
	e.seedUserType(govTypeDev, 1)
	ctx := context.Background()
	key := func(effect types.CapabilityEffect) types.CapabilityGrant {
		return types.CapabilityGrant{SubjectType: types.CapabilitySubjectUserType, Subject: govTypeDev, Capability: capAgent, Value: govAgentVal, Effect: effect, CreatedBy: "seed"}
	}
	add := fmt.Sprintf(`{"subject_type":"user_type","subject":%q,"capability":"agent","value":%q,"effect":"allow","keep_deny":true}`, govTypeDev, govAgentVal)

	// Held over no row, then a deny lands before the approval: the base moved, so the approval is stale.
	held := e.pending(e.call(e.alice, http.MethodPost, "/api/v1/permissions/grants", add))
	if _, err := e.pg.UpsertCapabilityGrant(ctx, key(types.CapabilityDeny)); err != nil {
		t.Fatal(err)
	}
	if w := e.call(e.bob, http.MethodPost, approvePath(held.ID), ""); w.Code != http.StatusConflict || wireReason(t, w) != reasonGovernanceChangeStale {
		t.Fatalf("approving the add after a deny landed = %d %s, want 409 %s", w.Code, w.Body, reasonGovernanceChangeStale)
	}
	if rows := e.grantRows(); len(rows) != 1 || rows[0].Effect != types.CapabilityDeny || e.agentAllowed(govTypeDev) {
		t.Fatalf("a stale approval lifted the deny: %+v", rows)
	}

	// With the deny in place, the add is refused at once and nothing is held.
	w := e.call(e.alice, http.MethodPost, "/api/v1/permissions/grants", add)
	if w.Code != http.StatusConflict || wireReason(t, w) != reasonCapabilityGrantDenyHeld {
		t.Fatalf("keep_deny over a deny under four-eyes = %d %s, want 409 %s", w.Code, w.Body, reasonCapabilityGrantDenyHeld)
	}
	if rows := e.grantRows(); len(rows) != 1 || rows[0].Effect != types.CapabilityDeny || e.agentAllowed(govTypeDev) {
		t.Fatalf("the refused add changed the grant: %+v", rows)
	}
}
