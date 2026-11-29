// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestOwningUnitQueuedSeesAPinMadeStrictWhileWaiting: a workspace made strict while a run waited in the queue is
// judged at the start, which reads the pins again as a launch does, not replayed from the queue row.
func TestOwningUnitQueuedSeesAPinMadeStrictWhileWaiting(t *testing.T) {
	ctx := context.Background()
	e := newGovEnvOn(t, throwawayPGPool(t))
	top := treeChild(t, e, `{"name":"oqs-top","mode":"pass_through","parent_id":"`+store.DefaultUnitID.String()+`"}`)
	owner := treeChild(t, e, `{"name":"oqs-owner","mode":"pass_through","parent_id":"`+top.ID.String()+`"}`)
	treeMember(t, e, top, types.CapabilitySubjectUser, "sub-oqs", 0, true)
	ws := seedPinnableWorkspace(t, e, "oqs-ws")
	if _, err := e.pg.SetWorkspaceOwningUnit(ctx, ws.ID, &owner.ID); err != nil {
		t.Fatal(err)
	}
	auth, _ := json.Marshal(queueAuthority{Sub: "sub-oqs", Role: "user", UserType: types.UserTypeStandard, Groups: []string{}})
	req := createRunRequest{Agent: "claude-code", WorkspaceID: &ws.ID}
	rawReq, _ := json.Marshal(req)
	// The queue row as written while the pin was plain: no strict pins on it, and the unit the launch resolved
	// to, the owning unit, since a plain pin maps the person's oqs-top context down to it (pinCandidates).
	raw, _ := json.Marshal(queuedLaunch{Request: rawReq, UnitID: &owner.ID, OwningUnits: []uuid.UUID{owner.ID}})
	run := types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: "sub-oqs"}
	promoted := store.PromotedRun{Run: run, Entry: store.RunQueueEntry{Authority: auth, Launch: raw}}

	st, err := newQueuedStart(ctx, ctx, promoted)
	if err != nil {
		t.Fatal(err)
	}
	if _, end := e.srv.queueGovernance(st, req); end != nil {
		t.Fatalf("control: a plain pin the person's context covers ended the start: %+v", end)
	}

	// The workspace is made strict while the run waits.
	if err := store.SetWorkspaceOwningUnitQ(ctx, e.pool, ws.ID, &owner.ID, true); err != nil {
		t.Fatal(err)
	}
	st, err = newQueuedStart(ctx, ctx, promoted)
	if err != nil {
		t.Fatal(err)
	}
	if _, end := e.srv.queueGovernance(st, req); end == nil {
		t.Error("a workspace made strict while the run waited was not judged at the start")
	}
}
