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

// reconcileFinalizeTimeout bounds the WHOLE finalize tail (GetRun, CAS, audit
// writes, the revoke cascade, and StopSandbox) so one wedged ContainerStop cannot
// hang the single-threaded sweeper — or the boot pass that gates serveAndShutdown,
// where an unbounded StopSandbox would keep the control plane from ever serving
// /healthz and crashloop the pod. Generous: it must cover a
// graceful SIGTERM→SIGKILL stop (the driver's own stopTimeout is 10s) plus the
// revoke cascade, so 2× that with headroom.
const reconcileFinalizeTimeout = 60 * time.Second

// reconcileFinalize transitions a stranded run to a terminal state — conditional
// on it still being non-terminal so a concurrent kill/complete is never clobbered
// — then runs the revoke cascade and (best-effort) tears the sandbox down.
func (s *Server) reconcileFinalize(ctx context.Context, runID uuid.UUID, to types.RunState, ref, reason string) {
	s.reconcileFinalizeHint(ctx, runID, to, ref, reason, "")
}

// reconcileFinalizeHint is reconcileFinalize for a run finalized from a runner status: a failed run
// records hint, the status's FailureHint, as its failure hint in place of reason, which the audit keeps.
// An empty hint is reconcileFinalize exactly.
func (s *Server) reconcileFinalizeHint(ctx context.Context, runID uuid.UUID, to types.RunState, ref, reason, hint string) {
	s.reconcileFinalizeWith(ctx, runID, to, ref, reason, hint, nil, nil)
}

// reconcileFinalizeExit is reconcileFinalizeHint for a run finalized from the agent's own status st, which may
// know the exit the agent made: the run stores it, as the completion watcher stores what it saw. It reports whether
// this call ended the run.
func (s *Server) reconcileFinalizeExit(ctx context.Context, runID uuid.UUID, to types.RunState, ref, reason string, st runner.Status) bool {
	return s.reconcileFinalizeWith(ctx, runID, to, ref, reason, st.FailureHint, nil, st.ExitCode)
}

// strandedSnapshot is what a sweep read when it judged a run stranded. The end lands only while the run still
// holds it (UpdateRunStateIfStranded).
type strandedSnapshot struct {
	ref, execID string
	claimed     time.Time     // the heartbeat the sweep's claim wrote, which must still be the last; zero asks for none
	staleAfter  time.Duration // how old the watcher's last heartbeat must be; 0 asks for no age
}

// runStrandedEnder is the optional store write that holds a stranded run's end to its snapshot.
type runStrandedEnder interface {
	UpdateRunStateIfStranded(ctx context.Context, id uuid.UUID, from, to types.RunState, ref, execID string, claimed time.Time, staleAfter time.Duration) (bool, error)
}

// reconcileFinalizeStranded is reconcileFinalize for a run a sweep judged stranded from snap: the end is
// dropped when the run has moved on since the sweep read it. It reports whether this call ended the run.
func (s *Server) reconcileFinalizeStranded(ctx context.Context, runID uuid.UUID, to types.RunState, reason string, snap strandedSnapshot) bool {
	return s.reconcileFinalizeWith(ctx, runID, to, snap.ref, reason, "", &snap, nil)
}

// runNotKeptEnder is the optional store write that holds a sweep's end off a kept run.
type runNotKeptEnder interface {
	UpdateRunStateIfNotKept(ctx context.Context, id uuid.UUID, from, to types.RunState, exit *int) (bool, error)
}

// casRunStateStranded is casRunState for a stranded end, held in the write itself to what the sweep judged: with
// a snapshot the end lands only on that snapshot, and without one only on a run that is not kept. A store that can
// do neither, and an end from QUEUED, is casRunStateExit. An end held to a snapshot saw no exit (no caller passes
// both), so that write carries none.
func (s *Server) casRunStateStranded(ctx context.Context, runID uuid.UUID, from, to types.RunState, snap *strandedSnapshot, exit *int) (bool, error) {
	ender, stranded := s.cfg.Store.(runStrandedEnder)
	keeper, notKept := s.cfg.Store.(runNotKeptEnder)
	held := snap != nil && stranded
	if !held && (snap != nil || !notKept || from == types.RunQueued) {
		return s.casRunStateExit(ctx, runID, from, to, exit)
	}
	release := func() {}
	if from == types.RunRunning && to.IsTerminal() {
		release = s.FenceRunStarts(ctx, runID)
	}
	var applied bool
	var err error
	if held {
		applied, err = ender.UpdateRunStateIfStranded(ctx, runID, from, to, snap.ref, snap.execID, snap.claimed, snap.staleAfter)
	} else {
		applied, err = keeper.UpdateRunStateIfNotKept(ctx, runID, from, to, exit)
	}
	release()
	s.runStateMoved(runID, from, to, applied)
	return applied, err
}

// reconcileFinalizeWith is reconcileFinalizeHint that also holds the end to snap, when it is not nil, and stores
// exit, the agent's exit when this end knows it, on the run it ends. It reports whether this call ended the run.
func (s *Server) reconcileFinalizeWith(ctx context.Context, runID uuid.UUID, to types.RunState, ref, reason, hint string, snap *strandedSnapshot, exit *int) bool {
	// The run's lock is held from the read below through the tail's computer folder pass (lockRunEnd).
	ctx, unlock, locked := s.lockRunEnd(ctx, runID, endHoldSweep)
	if !locked {
		return false
	}
	defer unlock()
	// Bound the whole tail: the sweep loop and the boot pass call
	// this SYNCHRONOUSLY, so an unbounded wedged StopSandbox would stall adoption
	// for the process lifetime (or block boot from serving).
	ctx, cancel := context.WithTimeout(ctx, reconcileFinalizeTimeout)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: reconcile get run failed",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	}
	if isTerminalRunState(cur.State) {
		return false // already finalized (e.g. a concurrent kill won)
	}
	if runIsKept(cur) {
		return false // stopped on purpose and kept; the lease sweep owns its end
	}
	if snap != nil && (cur.SandboxRef != snap.ref || cur.AgentExecID != snap.execID) {
		return false // the run moved on since the sweep read it: its dispatcher recorded a sandbox or an exec
	}
	// A run its runner holds is ended by the runner, which this must not race: one with a sandbox there
	// (an interactive run has no execution row: dispatch never Execs its task) and one handed a task (its durable exit
	// receipt). One with neither (a crash between create and dispatch, or before the task was sent) has nothing on the
	// runner to report, so it is finalized here like any other run that was never dispatched. So is one whose runner
	// answers that it was never given the task, when the end is held to a claim (runnerNeverGivenTask).
	if cur.Placement == types.PlacementLocal && cur.RunnerID != nil {
		if cur.SandboxRef == "" && s.runnerReceived(ctx, runID, *cur.RunnerID) {
			return false
		}
		if cur.SandboxRef != "" && (snap == nil || snap.claimed.IsZero() || !s.runnerNeverGivenTask(ctx, cur)) {
			return false
		}
	}
	// The exit is stored with the move, and only when it is the agent's (agentExitOf). A run whose kernel policy was
	// lost did not exit "99" by itself, and one whose policy record cannot be read, or is absent, may not have either,
	// so the status's hint worded from that code is copied to neither, as the completion watcher stamps none.
	var stored *int
	if exit != nil {
		var verdict kernelVerdict
		if stored, verdict = s.agentExitOf(ctx, runID, *exit); verdict != kernelEnforceNone {
			hint = ""
		}
	}
	applied, err := s.casRunStateStranded(ctx, runID, cur.State, to, snap, stored)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: reconcile finalize failed",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	}
	if !applied {
		return false // someone else won the transition
	}
	s.runTraceRootStranded(ctx, cur)
	if hint == "" {
		hint = reason
	}
	if to == types.RunFailed && hint != "" {
		// Optional-interface, best-effort, in the shape failAndRevoke already
		// uses: reconcileFinalize also finalizes successful terminal states, so
		// the hint write is gated strictly on the FAILED transition — writing it
		// unconditionally would paint a red reason chip on a completed run.
		if herr := s.cfg.Store.SetRunFailureHint(ctx, runID, hint); herr != nil {
			slog.WarnContext(ctx, "wardynd: could not persist reconciled run failure hint",
				slog.String("run_id", runID.String()), slog.Any("err", herr))
		}
	}
	// Shared terminal tail (audit run.reconcile → revoke cascade → sandbox
	// teardown with a teardown_error audit on failure → workspace/record
	// settlement). The completion watcher runs the IDENTICAL sequence via
	// finalizeRunTail, so a swallowed StopSandbox error (which would abandon a
	// live/routable container the now-terminal run's next boot skips) can never
	// creep back into just one of the two finalize paths. A scan/verify run that
	// never delivered its result fails fast instead of hanging the workspace; a
	// record run's evidence is captured from whatever audit events landed.
	s.finalizeRunTail(ctx, runID, ref, "run.reconcile", "success",
		map[string]any{"to": string(to), "reason": reason})
	return true
}
