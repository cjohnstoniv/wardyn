// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"time"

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

// gatedWatch is what a watcher does with a probe after watchGatedStart.
type gatedWatch int

const (
	gatedWatchOn    gatedWatch = iota // not a held start, or a confirmed current RUNNING run: watch as any run
	gatedWatchRetry                   // unread: nothing else this tick, probe again on the next
	gatedWatchStop                    // the start is unfinished, or is not the one this watcher adopted: stop watching
)

// endInterruptedGatedStart is the watcher sweep's rule for a claimed run whose agent pod was created held for the
// policy readback (runner.SandboxSpec.GateAgent): a STARTING run with a sandbox, whose probe answers a gate state. It
// reports false for any other run, a probe error included (ErrRunnerOffline among them), so the existing paths run;
// their own probe's sample goes through endGatedSample too.
func (s *Server) endInterruptedGatedStart(ctx context.Context, run types.AgentRun, claim watcherClaim) bool {
	if run.State != types.RunStarting || run.SandboxRef == "" {
		return false
	}
	st, err := s.probeAgent(ctx, run.SandboxRef, "")
	return err == nil && s.endGatedSample(run, st, claim)
}

// endGatedSample is the rule on one probe sample st of a claimed run: for a STARTING run with a sandbox whose sample
// answers a gate state it hands the run to endLostStart and reports true, with no watcher and no other handling of
// st: its dispatcher may still be waiting for the pod's containers. Once the claim's grace has passed the run is probed
// again, for the gate state its end names. A run not ended then is claimed again once the claim's lease goes stale. Any
// other run or sample reports false.
func (s *Server) endGatedSample(run types.AgentRun, st runner.Status, claim watcherClaim) bool {
	if run.State != types.RunStarting || run.SandboxRef == "" || st.GateState == "" {
		return false
	}
	s.endLostStart(run.ID, claim, func(ctx context.Context) bool {
		st, err := s.probeAgent(ctx, run.SandboxRef, run.AgentExecID)
		return err == nil && st.GateState != "" &&
			s.endGatedStart(ctx, run.ID, run.SandboxRef, run.AgentExecID, st.GateState, claim.stamp)
	})
	return true
}

// watchGatedStart keeps a watcher off a held start that is unfinished (a run it adopted on a probe error, or on an
// older server). A probe st with no gate state, or one after checked is set, is watched as any run. Otherwise the run
// is read first, and nothing else handles st until it has been: a current RUNNING run sets checked, so it is read once
// per watcher, and is then watched as any run, st included; any other run stops the watcher. It never ends the start:
// its own stamps hide whether a dispatcher is alive, so it lets the lease go stale and the sweep's rule decides.
func (s *Server) watchGatedStart(ctx context.Context, runID uuid.UUID, ref, execID string, st runner.Status, checked *bool) gatedWatch {
	if st.GateState == "" || *checked {
		return gatedWatchOn
	}
	cur, err := s.cfg.Store.GetRun(ctx, runID)
	switch {
	case err != nil:
		return gatedWatchRetry
	case cur.State == types.RunRunning && cur.SandboxRef == ref && cur.AgentExecID == execID:
		*checked = true
		return gatedWatchOn
	}
	return gatedWatchStop
}

// endGatedStart ends a held start whose dispatcher is gone, and reports whether it did. Under the run's operation
// lock, which a release also takes, it re-reads the run and moves it from STARTING to FAILED only while the row still
// holds the ref and exec id the sweep read and claimed, the heartbeat its claim wrote: a dispatcher that stamped since is
// alive, and may be waiting for the pod with the lock given back. The shared terminal tail then revokes the run's
// credentials and stops its sandbox. gateState is the gate state the probe read, which the hint and the row's reason
// name.
func (s *Server) endGatedStart(ctx context.Context, runID uuid.UUID, ref, execID, gateState string, claimed time.Time) bool {
	lctx, unlock, ok, _ := s.tryHoldRunEnd(ctx, runID, endHoldSweep)
	if !ok {
		return false
	}
	defer unlock()
	lctx, cancel := context.WithTimeout(lctx, reconcileFinalizeTimeout)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(lctx, runID)
	if err != nil || cur.State != types.RunStarting || cur.SandboxRef != ref || cur.AgentExecID != execID {
		return false
	}
	applied, err := s.casRunStateStranded(lctx, runID, types.RunStarting, types.RunFailed, &strandedSnapshot{ref: ref, execID: execID, claimed: claimed}, nil)
	if err != nil || !applied {
		return false
	}
	s.runTraceRootStranded(lctx, cur)
	// The failure hint and the tail, as reconcileFinalizeWith writes them for a FAILED end.
	reason := gatedStartInterrupted(gateState)
	if herr := s.cfg.Store.SetRunFailureHint(lctx, runID, reason); herr != nil {
		slog.WarnContext(lctx, "wardynd: could not persist a held start's failure hint",
			slog.String("run_id", runID.String()), slog.Any("err", herr))
	}
	s.finalizeRunTail(lctx, runID, ref, "run.reconcile", "success",
		map[string]any{"to": string(types.RunFailed), "reason": reason})
	return true
}
