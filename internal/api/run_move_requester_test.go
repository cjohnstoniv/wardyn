// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestMoveJudgementRevivesDeniedRowsNameTheRequester: the owner's ceiling a move's judgement reads writes its
// run.revive denied row as the person who asked, and says a move was refused. The same read for a revive writes
// no such key.
func TestMoveJudgementRevivesDeniedRowsNameTheRequester(t *testing.T) {
	rec := &recRecorder{}
	s := New(Config{Audit: rec})
	run := newFinalizeRun()
	run.Placement = types.PlacementLocal
	c := ownerCeiling{profile: "Interns", denyPlacements: []types.Placement{types.PlacementLocal}}

	if rerr := s.revivePlacementDenied(withMoveRefusal(context.Background()), run, c, types.ActorHuman, "owner@corp.example"); rerr == nil {
		t.Fatal("a profile that denies the run's placement admitted it")
	}
	if rerr := s.revivePlacementDenied(context.Background(), run, c, types.ActorHuman, "owner@corp.example"); rerr == nil {
		t.Fatal("a profile that denies the run's placement admitted it on a revive")
	}
	rows := rec.snapshot()
	if len(rows) != 2 {
		t.Fatalf("%d audit rows, want one for the move and one for the revive", len(rows))
	}
	for i, wantMove := range []bool{true, false} {
		row := rows[i]
		if row.Action != "run.revive" || row.Outcome != "denied" || row.ActorType != types.ActorHuman || row.Actor != "owner@corp.example" {
			t.Errorf("row %d = %s %s by %s %s, want run.revive denied by the person who asked", i, row.Action, row.Outcome, row.ActorType, row.Actor)
		}
		var data map[string]any
		if err := json.Unmarshal(row.Data, &data); err != nil {
			t.Fatal(err)
		}
		if _, has := data["move_refused"]; has != wantMove {
			t.Errorf("row %d data %v: move_refused present %v, want %v", i, data, has, wantMove)
		}
	}
}

// TestMoveJudgementOfADeletedComponentNamesTheRequester drives the whole judgement a move makes of its destination
// (the call run_move.go and run_move_exec.go make) on a run whose organisation component is gone: the refusal is
// the move's, and its run.revive denied row is the requester's and says a move was refused. The actor the callers
// pass is what the row carries, so a caller that passed the system actor fails this.
func TestMoveJudgementOfADeletedComponentNamesTheRequester(t *testing.T) {
	f, _ := newOwnerFixture(t)
	f.withRunComponents(reviveOrgRow) // no organisation component exists: the row is gone
	run := f.st.run
	_, ref, err := f.srv.judgeMoveDestination(context.Background(), types.ActorHuman, "admin@corp.example", run, runSandboxSpecRecord{},
		moveDest{Placement: run.Placement}, runner.Capabilities{}, types.SiteConfig{})
	if err != nil || ref == nil || ref.status != http.StatusForbidden || ref.reason != reasonMoveDestinationRefused || ref.layer != "governance_unit" {
		t.Fatalf("judgement = %+v %v, want 403 %s at layer governance_unit", ref, err, reasonMoveDestinationRefused)
	}
	var denied []types.AuditEvent
	for _, ev := range f.audit.eventsFor(run.ID, "run.revive") {
		if ev.Outcome == "denied" {
			denied = append(denied, ev)
		}
	}
	if len(denied) != 1 {
		t.Fatalf("%d run.revive denied rows, want 1", len(denied))
	}
	ev := denied[0]
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if ev.ActorType != types.ActorHuman || ev.Actor != "admin@corp.example" || data["reason"] != reasonOwnerComponentGone || data["move_refused"] != true {
		t.Errorf("row = %s %s data %v, want the requester, reason %s and move_refused", ev.ActorType, ev.Actor, data, reasonOwnerComponentGone)
	}
}
