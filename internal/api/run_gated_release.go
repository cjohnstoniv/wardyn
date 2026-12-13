// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A held start (WARDYN_START_AFTER_READBACK=on with extra containers): the runner creates the run's agent
// pod held, so nothing in it runs before the release; dispatch releases it only after its proxy's report
// enforced the start, under the run's lock, and starts the run only when the release was both confirmed
// and fenced by that lock.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	gateReleaseLockWait    = 10 * time.Second
	gateReleaseCallTimeout = 30 * time.Second
)

// errGateFenceLost is the failure of a release the runner confirmed after the run's lock was lost or after
// the call's deadline: the pod was released, but not while this dispatch was serialized with every writer
// that ends or supersedes the run's start.
var errGateFenceLost = errors.New("the run's lock was lost or its release call ran out of time before the release was answered")

// holdsExtras reports whether a run's agent pod is created held: with WARDYN_START_AFTER_READBACK=on, a run
// with extra containers starts nothing in its pod before its proxy's report.
func (s *Server) holdsExtras(extras []runner.ExtraContainer) bool {
	return s.cfg.StartAfterReadback && len(extras) > 0
}

// auditCreatedDrives is the drive-mount row written once the create answered. A held start's row is written
// at its release instead (releaseGatedStart), after the driver's last drive check there.
func (s *Server) auditCreatedDrives(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec, sb runner.Sandbox, p dispatchParams) {
	if spec.GateAgent || sb.GateUID != "" {
		return
	}
	s.auditDriveMount(ctx, run.ID, run.CreatedBy, run.MachineKind, p.Drives, p.PortalDrives)
}

// gateHonoured reports whether the runner held the agent exactly when dispatch asked it to: a run asks for a hold
// when it has extra containers to hold behind its proxy's report, and an adopted run always asks, because its pod is
// held by its own gate until it is released. A held pod for a start that asked for none, or none for one that asked,
// fails the run with its sandbox stopped. The sandbox's
// ref is recorded on the run first, so a stop that fails leaves the terminal-sandbox sweep a ref to retry; that
// records only the handle, and certifies neither its proxy nor its start. A ref that cannot be recorded is
// handled as for any created sandbox (abortUnrecordedSandbox).
func (s *Server) gateHonoured(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec, sb runner.Sandbox) bool {
	if (spec.GateAgent || spec.PodAdoption != nil) == (sb.GateUID != "") {
		return true
	}
	if err := s.recordSandboxRef(ctx, run.ID, sb.Ref); err != nil {
		s.abortUnrecordedSandbox(ctx, run.ID, sb.Ref, err)
		return false
	}
	// A pod the runner holds has started nothing; one it was asked to hold and did not may have.
	s.abortSandbox(ctx, run.ID, sb.Ref, proxyStartRec{}, "gate_not_honoured", nil, sb.GateUID != "")
	return false
}

// gateLeftStarting is a held start whose create was cancelled before its release. true, with no lock and no
// release, for a run already out of STARTING: a kill's conditional write won, and dispatch's RUNNING write
// then loses and stops the sandbox. A run still STARTING, or a read that errors, fails with its sandbox
// stopped.
func (s *Server) gateLeftStarting(ctx context.Context, run types.AgentRun, ref string) bool {
	if cur, err := s.cfg.Store.GetRun(ctx, run.ID); err == nil && cur.State != types.RunStarting {
		return true
	}
	s.abortUnconfirmedSandbox(ctx, run.ID, ref, proxyStartRec{}, "gate_release_unconfirmed", nil)
	return false
}

// gateStartHeld is the release's re-read under the run's lock. left is a run no longer STARTING, which is not
// released. why is non-empty when the reads do not show this sandbox's run STARTING with its start enforced
// at start's generation; a read that errors never allows the release.
func (s *Server) gateStartHeld(lctx context.Context, runID uuid.UUID, ref string, start proxyStartRec) (left bool, why string) {
	cur, err := s.cfg.Store.GetRun(lctx, runID)
	switch {
	case err != nil:
		return false, "gate_release_unconfirmed"
	case cur.State != types.RunStarting:
		return true, ""
	case cur.SandboxRef != ref:
		return false, "gate_release_unconfirmed"
	}
	st, ok := s.cfg.Store.(store.RunProxyStarts)
	if !ok {
		return false, "gate_release_unconfirmed"
	}
	p, found, err := st.ActiveProxyStart(lctx, runID)
	if err != nil || !found || p.Generation != start.gen || p.State != types.ProxyStartEnforced {
		return false, "gate_release_unconfirmed"
	}
	return false, ""
}

// releaseGatedStart releases a held agent pod (sb.GateUID set) once its start is enforced, and waits for it to
// start; true at once for a sandbox that is not held. The release is sent only under the run's lock, after
// reads in that lock show the run STARTING with this sandbox and its start enforced, so every writer that
// ends or supersedes the start is fully before or fully after it. It counts only when the runner confirmed it
// and the lock was held throughout the call, within the call's deadline; anything else attempts to fail the
// run and stop its sandbox (failGatedRelease). false means the run must not start: a failure and a stop were
// attempted, and a store or runner failure can leave the run STARTING or its stop unconfirmed. auditHeldStart, when set, runs once
// the pod's containers have started, after the drive-mount row.
func (s *Server) releaseGatedStart(ctx, createCtx context.Context, run types.AgentRun, sb *runner.Sandbox, start proxyStartRec, p dispatchParams, auditHeldStart func()) bool {
	if sb.GateUID == "" {
		return true
	}
	if createCtx.Err() != nil {
		return s.gateLeftStarting(ctx, run, sb.Ref)
	}
	lctx, unlock, ok := s.lockRunOpWithin(createCtx, run.ID, gateReleaseLockWait)
	if !ok {
		if createCtx.Err() != nil {
			return s.gateLeftStarting(ctx, run, sb.Ref)
		}
		s.abortUnconfirmedSandbox(ctx, run.ID, sb.Ref, proxyStartRec{}, "gate_release_busy", nil)
		return false
	}
	if left, why := s.gateStartHeld(lctx, run.ID, sb.Ref, start); left || why != "" {
		unlock()
		if left {
			return true
		}
		s.abortUnconfirmedSandbox(ctx, run.ID, sb.Ref, proxyStartRec{}, why, nil)
		return false
	}
	gr, isReleaser := s.cfg.Runner.(runner.GateReleaser)
	if !isReleaser {
		return s.failGatedRelease(ctx, lctx, unlock, false, run, sb,
			fmt.Errorf("%w: %w", runner.ErrGateNotReleased, runner.ErrGatedStartUnsupported), auditStepReleaseGate)
	}
	rctx, cancel := context.WithTimeout(lctx, gateReleaseCallTimeout)
	err := gr.ReleaseGate(rctx, runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: start.gen})
	expired := rctx.Err() != nil // before cancel(): a kill or a known lock loss (lctx), or the call's deadline
	lost := lockLost(lctx)       // the database's answer: held now means held throughout the call
	cancel()
	if err != nil || expired || lost {
		return s.failGatedRelease(ctx, lctx, unlock, lost, run, sb, err, auditStepReleaseGate)
	}
	unlock()
	// Outside the lock: the release applied under it, and the wait is for the pod's containers.
	onWaiting, endWait := s.runStatusDetailWriter(ctx, run.ID)
	where, err := gr.AwaitGatedStart(createCtx, runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: start.gen}, onWaiting)
	endWait()
	if err != nil {
		return s.failGatedRelease(ctx, lctx, func() {}, true, run, sb, err, auditStepAwaitGate)
	}
	sb.Where = where
	s.bindAdoptedPod(ctx, run, *sb, start.gen) // an adopted run's row, bound to the pod just released; a no-op for any other
	s.auditSandboxStart(ctx, run, *sb)
	s.auditDriveMount(ctx, run.ID, run.CreatedBy, run.MachineKind, p.Drives, p.PortalDrives)
	if auditHeldStart != nil {
		auditHeldStart() // the agent's containers are up: the managed settings row says what they were started with
	}
	return true
}

// failGatedRelease fails a held start whose release was not both confirmed and fenced, or whose start after
// the release failed (step auditStepAwaitGate). The order is the contract. While the hold is live and the lock
// verified held, FAILED from STARTING is written first, inside the lock on a bound of its own, so it is
// serialized with every writer that supersedes the start, and the lock is released after it. A hold that was
// lost or ended is released first, then FAILED from STARTING is written on ctx. Then the run.create failure
// row with what the pod did (gate; not_held only in server mode, since a runner's answer carries no
// ErrGateHoldLost), the stop, and, after a write that did not win, FAILED from STARTING once
// more: a run another writer ended loses again with no effects, and one whose first write errored is tried
// again. Always false.
func (s *Server) failGatedRelease(ctx, lctx context.Context, unlock func(), lost bool, run types.AgentRun, sb *runner.Sandbox, err error, step string) bool {
	gate := "unknown"
	switch {
	case err == nil || step == auditStepAwaitGate:
		gate = "released" // the runner confirmed the release
	case errors.Is(err, runner.ErrGateNotReleased) && errors.Is(err, runner.ErrGateHoldLost):
		gate = "not_held" // no release applied, but the pod was no longer held: the containers may have started
	case errors.Is(err, runner.ErrGateNotReleased):
		gate = "not_released"
	}
	cause := err
	if cause == nil {
		cause = errGateFenceLost
	}
	hint, reason := createFailureHint(run, cause)
	// A release's containers start at the gate (an adopted pod's are the platform's own), so the run.complete row that
	// says the agent never started is written only where the runner confirmed no release applied.
	neverStarted := gate == "not_released"
	var won bool
	if lctx.Err() == nil && !lost {
		fctx, cancel := context.WithTimeout(lctx, keepRebootedRunTimeout)
		won = s.failRun(fctx, run.ID, types.RunStarting, hint, neverStarted)
		cancel()
		unlock()
	} else {
		unlock() // a lost or ended hold still holds its connection until it is released
		won = s.failRun(ctx, run.ID, types.RunStarting, hint, neverStarted)
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
		mustJSON(map[string]any{"sandbox_ref": sb.Ref, "error": auditStep(ctx, step, cause, slog.String("run_id", run.ID.String())), "reason": reason, "gate": gate})))
	s.recordPodAdoptionFailure(ctx, run, cause, gate)
	s.stopSandboxOrAudit(ctx, run.ID, sb.Ref, "run.create")
	if !won {
		// Lost or a store error; a CAS from STARTING again: a run another writer ended loses again, with no effects.
		s.failRun(ctx, run.ID, types.RunStarting, hint, neverStarted)
	}
	return false
}
