// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gatedStartInterrupted is the reason a sweep records for a held start whose dispatcher is gone.
const gatedStartInterrupted = "Reconciled: the run's start was interrupted while its sandbox was held for the policy readback (dispatcher lost)"

// endInterruptedGatedStart is the watcher sweep's rule for a claimed run whose agent pod was created held for the
// policy readback (runner.SandboxSpec.GateAgent): a STARTING run with a sandbox, whose probe answers a gate state. It
// reports false for any other run, a probe error included (ErrRunnerOffline among them), so the existing paths run.
// For a held start it ends the run (endGatedStart), counts it in finalized when it ended, and reports true either
// way, with no watcher: a run not ended this pass is claimed again once the claim's lease goes stale.
func (s *Server) endInterruptedGatedStart(ctx context.Context, run types.AgentRun, finalized *int) bool {
	if run.State != types.RunStarting || run.SandboxRef == "" {
		return false
	}
	st, err := s.probeAgent(ctx, run.SandboxRef, "")
	if err != nil || st.GateState == "" {
		return false
	}
	if ended, _ := s.endGatedStart(ctx, run.ID, run.SandboxRef, run.AgentExecID); ended {
		*finalized++
	}
	return true
}

// watchedGatedStartEnded is endInterruptedGatedStart for a run a watcher adopted before the sweep's rule could see
// it (a probe error, or an older server): on a probe st that answers a gate state, while checked is false, it tries
// endGatedStart. It reports true when the run ended, and the watcher then stops. A settled read that did not end the
// run sets checked, so a RUNNING gated run is read under the lock once per watcher, never per tick; a lock it could
// not take, or a read that failed, leaves checked false for the next tick.
func (s *Server) watchedGatedStartEnded(ctx context.Context, runID uuid.UUID, ref, execID string, st runner.Status, checked *bool) bool {
	if st.GateState == "" || *checked {
		return false
	}
	ended, settled := s.endGatedStart(ctx, runID, ref, execID)
	if settled && !ended {
		*checked = true
	}
	return ended
}

// endGatedStart ends a held start whose dispatcher is gone (its watcher lease went stale). Under the run's
// operation lock, which a release also takes, it re-reads the run and moves it from STARTING to FAILED only
// while the row still holds the ref and exec id the sweep read; the shared terminal tail then revokes the
// run's credentials and stops its sandbox. A run whose dispatcher won RUNNING first is left alone, and so is
// a lock it cannot take now or a read that fails: settled is false for those, and the next pass reads again.
func (s *Server) endGatedStart(ctx context.Context, runID uuid.UUID, ref, execID string) (ended, settled bool) {
	lctx, unlock, ok, _ := s.tryHoldRunEnd(ctx, runID, endHoldSweep)
	if !ok {
		return false, false
	}
	defer unlock()
	lctx, cancel := context.WithTimeout(lctx, reconcileFinalizeTimeout)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(lctx, runID)
	if err != nil {
		return false, false
	}
	if cur.State != types.RunStarting || cur.SandboxRef != ref || cur.AgentExecID != execID {
		return false, true
	}
	applied, err := s.casRunStateStranded(lctx, runID, types.RunStarting, types.RunFailed, &strandedSnapshot{ref: ref, execID: execID})
	if err != nil || !applied {
		return false, err == nil
	}
	// The failure hint and the tail, as reconcileFinalizeWith writes them for a FAILED end.
	if setter, ok := s.cfg.Store.(runFailureHintSetter); ok {
		if herr := setter.SetRunFailureHint(lctx, runID, gatedStartInterrupted); herr != nil {
			slog.WarnContext(lctx, "wardynd: could not persist a held start's failure hint",
				slog.String("run_id", runID.String()), slog.Any("err", herr))
		}
	}
	s.finalizeRunTail(lctx, runID, ref, "run.reconcile", "success",
		map[string]any{"to": string(types.RunFailed), "reason": gatedStartInterrupted})
	return true, true
}
