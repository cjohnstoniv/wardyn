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

// The reason a sweep records for a held start whose dispatcher is gone, by the gate state its probe read:
// held, released, or another state, which names neither.
const (
	gatedStartInterruptedHeld     = "Reconciled: the run's start was interrupted while its sandbox was held for the policy readback (dispatcher lost)"
	gatedStartInterruptedReleased = "Reconciled: the run's start was interrupted after its sandbox was released from the policy readback hold (dispatcher lost)"
	gatedStartInterruptedOther    = "Reconciled: the run's start, created held for the policy readback, was interrupted (dispatcher lost)"
)

// gatedStartInterrupted is the reason for a held start whose probe read gateState.
func gatedStartInterrupted(gateState string) string {
	switch gateState {
	case "held":
		return gatedStartInterruptedHeld
	case "released":
		return gatedStartInterruptedReleased
	}
	return gatedStartInterruptedOther
}

// gatedEnd is what endGatedStart decided under the run's lock.
type gatedEnd int

const (
	// gatedEndBusy is no decision: the lock was held, the read failed, or the write failed or lost to another
	// writer. The caller decides again on its next pass.
	gatedEndBusy gatedEnd = iota
	// gatedEndEnded is the run moved from STARTING to FAILED by this call, with the terminal tail run.
	gatedEndEnded
	// gatedEndRunning is the run RUNNING with the ref and exec id read: its dispatcher won the release.
	gatedEndRunning
	// gatedEndObsolete is a run in any other state, or one that no longer holds the ref and exec id read.
	gatedEndObsolete
)

// gatedWatch is what a watcher does with a probe after watchGatedStart.
type gatedWatch int

const (
	gatedWatchOn    gatedWatch = iota // not a held start, or a confirmed current RUNNING run: watch as any run
	gatedWatchRetry                   // undecided: nothing else this tick, probe again on the next
	gatedWatchStop                    // ended, or nothing left for this watcher: stop watching
)

// endInterruptedGatedStart is the watcher sweep's rule for a claimed run whose agent pod was created held for the
// policy readback (runner.SandboxSpec.GateAgent): a STARTING run with a sandbox, whose probe answers a gate state. It
// reports false for any other run, a probe error included (ErrRunnerOffline among them), so the existing paths run;
// their own probe's sample goes through endGatedSample too.
func (s *Server) endInterruptedGatedStart(ctx context.Context, run types.AgentRun, finalized *int) bool {
	if run.State != types.RunStarting || run.SandboxRef == "" {
		return false
	}
	st, err := s.probeAgent(ctx, run.SandboxRef, "")
	return err == nil && s.endGatedSample(ctx, run, st, finalized)
}

// endGatedSample is the rule on one probe sample st of a claimed run: for a STARTING run with a sandbox whose sample
// answers a gate state it tries endGatedStart, counts the run in finalized when it ended, and reports true whatever
// was decided, with no watcher and no other handling of st: a run not ended this pass is claimed again once the
// claim's lease goes stale. Any other run or sample reports false.
func (s *Server) endGatedSample(ctx context.Context, run types.AgentRun, st runner.Status, finalized *int) bool {
	if run.State != types.RunStarting || run.SandboxRef == "" || st.GateState == "" {
		return false
	}
	if s.endGatedStart(ctx, run.ID, run.SandboxRef, run.AgentExecID, st.GateState) == gatedEndEnded {
		*finalized++
	}
	return true
}

// watchGatedStart is endInterruptedGatedStart for a run a watcher adopted before the sweep's rule could see it (a
// probe error, or an older server). A probe st with no gate state, or one after checked is set, is watched as any
// run. Otherwise endGatedStart decides, and no other handling of st runs until it has: a run it ended, or one no
// longer as the watcher read it, stops the watcher; no decision (a lock found held, a failed read or write) leaves
// checked false and the watcher probes again next tick, even when st reads terminal; a current RUNNING run sets
// checked, so it is read under the lock once per watcher, and is then watched as any run, st included.
func (s *Server) watchGatedStart(ctx context.Context, runID uuid.UUID, ref, execID string, st runner.Status, checked *bool) gatedWatch {
	if st.GateState == "" || *checked {
		return gatedWatchOn
	}
	switch s.endGatedStart(ctx, runID, ref, execID, st.GateState) {
	case gatedEndRunning:
		*checked = true
		return gatedWatchOn
	case gatedEndBusy:
		return gatedWatchRetry
	}
	return gatedWatchStop
}

// endGatedStart ends a held start whose dispatcher is gone (its watcher lease went stale). Under the run's
// operation lock, which a release also takes, it re-reads the run and moves it from STARTING to FAILED only
// while the row still holds the ref and exec id the sweep read; the shared terminal tail then revokes the
// run's credentials and stops its sandbox. A run whose dispatcher won RUNNING first is gatedEndRunning; a lock
// it cannot take now, a read that fails, or a write that fails or loses is gatedEndBusy, and the next pass
// reads again; a run in any other state, or holding another ref or exec id, is gatedEndObsolete. gateState is
// the gate state the probe read, which the hint and the row's reason name.
func (s *Server) endGatedStart(ctx context.Context, runID uuid.UUID, ref, execID, gateState string) gatedEnd {
	lctx, unlock, ok, _ := s.tryHoldRunEnd(ctx, runID, endHoldSweep)
	if !ok {
		return gatedEndBusy
	}
	defer unlock()
	lctx, cancel := context.WithTimeout(lctx, reconcileFinalizeTimeout)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(lctx, runID)
	switch {
	case err != nil:
		return gatedEndBusy
	case cur.SandboxRef != ref || cur.AgentExecID != execID:
		return gatedEndObsolete
	case cur.State == types.RunRunning:
		return gatedEndRunning
	case cur.State != types.RunStarting:
		return gatedEndObsolete
	}
	applied, err := s.casRunStateStranded(lctx, runID, types.RunStarting, types.RunFailed, &strandedSnapshot{ref: ref, execID: execID}, nil)
	if err != nil || !applied {
		return gatedEndBusy
	}
	s.runTraceRootStranded(lctx, cur)
	// The failure hint and the tail, as reconcileFinalizeWith writes them for a FAILED end.
	reason := gatedStartInterrupted(gateState)
	if setter, ok := s.cfg.Store.(runFailureHintSetter); ok {
		if herr := setter.SetRunFailureHint(lctx, runID, reason); herr != nil {
			slog.WarnContext(lctx, "wardynd: could not persist a held start's failure hint",
				slog.String("run_id", runID.String()), slog.Any("err", herr))
		}
	}
	s.finalizeRunTail(lctx, runID, ref, "run.reconcile", "success",
		map[string]any{"to": string(types.RunFailed), "reason": reason})
	return gatedEndEnded
}
