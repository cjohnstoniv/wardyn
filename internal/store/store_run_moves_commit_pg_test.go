// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The commit records the source cleanup with the move, so the sweep owes it from the commit on, and inserts the
// move's success row on the same transaction; a refused commit writes neither.
func TestPG_RunMoves_CommitRecordsCleanupAndAudit(t *testing.T) {
	g := newMoveRig(t)
	ctx := t.Context()
	row := func(mv types.RunMove) *types.AuditEvent {
		return &types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &g.run.ID, ActorType: types.ActorSystem, Actor: "wardynd",
			Action: "run.move", Target: g.run.ID.String(), Outcome: "success", Data: json.RawMessage(`{"move_id":"` + mv.ID.String() + `"}`)}
	}
	rows := func() int {
		return g.count(`SELECT count(*) FROM audit_events WHERE action = 'run.move' AND target = $1`, g.run.ID.String())
	}
	stale, err := g.admit(g.src, g.dst, g.ref, g.gen+1, store.RunMoveLimits{})
	if err != nil {
		t.Fatal(err)
	}
	stale = g.importing(stale, "runner:"+g.dst.ID.String()+"/stale", "jti-stale")
	err = g.st.CommitRunMove(ctx, store.RunMoveCommit{MoveID: stale.ID, RunID: g.run.ID, PlacementFilled: true, Audit: row(stale)})
	if !errors.Is(err, store.ErrRunMovePauseChanged) {
		t.Fatalf("commit at another generation: %v, want ErrRunMovePauseChanged", err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("a refused commit wrote %d success rows", n)
	}
	if got, err := g.st.GetRunMove(ctx, stale.ID); err != nil || got.Cleanup != types.MoveCleanupNone {
		t.Fatalf("a refused commit left the move's cleanup %q (%v), want none", got.Cleanup, err)
	}
	if ok, err := g.st.EndRunMove(ctx, stale.ID, types.MoveFailed, "move_pause_changed", types.MoveCleanupNone); err != nil || !ok {
		t.Fatalf("end: %v %v", ok, err)
	}
	mv, err := g.admit(g.src, g.dst, g.ref, g.gen, store.RunMoveLimits{})
	if err != nil {
		t.Fatal(err)
	}
	mv = g.importing(mv, "runner:"+g.dst.ID.String()+"/moved", "jti-"+mv.ID.String())
	if err := g.st.CommitRunMove(ctx, store.RunMoveCommit{MoveID: mv.ID, RunID: g.run.ID, PlacementFilled: true, Audit: row(mv)}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if n := rows(); n != 1 {
		t.Errorf("success rows after the commit = %d, want 1", n)
	}
	got, err := g.st.GetRunMove(ctx, mv.ID)
	if err != nil || got.Cleanup != types.MoveCleanupPending || got.SourceRevoke != types.MoveSourceRevokePending {
		t.Errorf("committed move cleanup %q source revoke %q (%v), want both pending", got.Cleanup, got.SourceRevoke, err)
	}
}
