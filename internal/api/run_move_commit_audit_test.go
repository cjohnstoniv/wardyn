// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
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
