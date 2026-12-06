// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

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
