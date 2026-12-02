// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A server that prepares audit rows hands the move's success row to the commit's transaction, prepared, and records
// none after it; without a preparation the row is recorded once right after the commit. Either way the commit itself
// records the source cleanup.
func TestMoveExec_SuccessRowAndCleanupCommitWithTheMove(t *testing.T) {
	for _, prepared := range []bool{true, false} {
		name := "recorded after the commit"
		if prepared {
			name = "on the commit's transaction"
		}
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t)
			preparedRows := 0
			if prepared {
				f.srv.cfg.RunnerAuditPrepare = func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
					if ev.Action == "run.move" {
						preparedRows++
					}
					return ev, nil
				}
			}
			if code, body := f.move(t, "org"); code != http.StatusAccepted {
				t.Fatalf("move = %d %s, want 202", code, body)
			}
			if mv := f.only(t); mv.State != types.MoveCommitted || mv.Cleanup != types.MoveCleanupPending {
				t.Errorf("move = %s cleanup %q, want committed with the source cleanup pending", mv.State, mv.Cleanup)
			}
			f.ms.mmu.Lock()
			inTx := slices.Clone(f.ms.committedAudit)
			f.ms.mmu.Unlock()
			want := 0
			if prepared {
				want = 1
			}
			if len(inTx) != want || preparedRows != want {
				t.Fatalf("rows on the commit's transaction = %d (prepared %d), want %d", len(inTx), preparedRows, want)
			}
			if prepared && (inTx[0].Action != "run.move" || inTx[0].Outcome != "success" || inTx[0].RunID == nil || *inTx[0].RunID != f.run.ID) {
				t.Errorf("row on the commit's transaction = %s %s, want the run's run.move success", inTx[0].Action, inTx[0].Outcome)
			}
			if n := f.moveRows("success"); n != 1-want {
				t.Errorf("run.move success rows recorded after the commit = %d, want %d", n, 1-want)
			}
		})
	}
}

// A preparation that fails, or a read of the grants for the row's prior deliveries that fails at commit, ends the
// move before its commit: the run stays where it was, the move fails move_audit_unavailable, and no success row is
// written or handed to a transaction.
func TestMoveExec_FailedAuditPreparationDoesNotCommit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(f *moveFixture)
	}{
		{"preparer fails", func(f *moveFixture) {
			f.srv.cfg.RunnerAuditPrepare = func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
				if ev.Action == "run.move" && ev.Outcome == "success" {
					return types.AuditEvent{}, errors.New("the seal is unavailable")
				}
				return ev, nil
			}
		}},
		{"prior deliveries unreadable", func(f *moveFixture) {
			// The receipt read at commit (its second call) comes just before the row is built.
			f.fk.receiptAt = func(call int) moveRevokeState {
				if call >= 2 {
					f.ms.mmu.Lock()
					f.ms.grantsErr = errors.New("the grants are unreadable")
					f.ms.mmu.Unlock()
				}
				return moveRevokeState{Complete: true, ADO: moveADORevoked}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMoveFixture(t)
			tc.breakIt(f)
			before := f.current(t)
			f.move(t, "org")
			mv := f.only(t)
			if mv.State != types.MoveFailed || mv.Failure != reasonMoveAuditUnavailable || mv.CommittedAt != nil {
				t.Fatalf("move = %s %q committed %v, want failed %s and never committed", mv.State, mv.Failure, mv.CommittedAt, reasonMoveAuditUnavailable)
			}
			if run := f.current(t); run.SandboxRef != before.SandboxRef || run.Placement != before.Placement {
				t.Errorf("run moved to %s %q, want it left at %s %q", run.Placement, run.SandboxRef, before.Placement, before.SandboxRef)
			}
			f.ms.mmu.Lock()
			inTx := len(f.ms.committedAudit)
			f.ms.mmu.Unlock()
			if inTx != 0 || f.moveRows("success") != 0 {
				t.Errorf("success rows: %d on a transaction, %d recorded; want none", inTx, f.moveRows("success"))
			}
		})
	}
}
