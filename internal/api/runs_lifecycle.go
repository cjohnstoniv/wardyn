// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Terminal run lifecycle: the completion watcher, the shared finalize tail
// (finalizeRunTail — the ONE terminal sequence both the live watcher and the
// boot reconciler route through, ), the revoke cascade, failAndRevoke, and
// the kill handler. Split from runs_dispatch.go along the dispatch-vs-terminal
// seam: runs_dispatch.go gets a run STARTED; this file is everything that ends
// one.

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/lifecycle"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// completionWatcherReadRetryDelay is the pause before the watcher's second read of its run: a pool or
// connection error that has just happened would otherwise repeat at once.
const completionWatcherReadRetryDelay = 250 * time.Millisecond

// startCompletionWatcher launches the detached goroutine that blocks until the
// agent process exits and then propagates its outcome to the run's durable
// state + audit trail. Invariants it upholds:
//
//   - Detached context: it derives its context from s.cfg.BaseCtx (the daemon
//     rootCtx), NOT the request/dispatch ctx. The request ctx is cancelled the
//     moment the create-run handler returns, which would otherwise cancel
//     Runner.Wait and the watcher before the agent ever finishes. BaseCtx lives
//     for the daemon's lifetime (cancelled on shutdown).
//   - Killed-race guard: the terminal transition is a conditional store update
//     from RUNNING only (UpdateRunStateIf). A user may `wardyn run kill` mid-run,
//     moving the run to KILLED and tearing the sandbox down; the watcher must
//     NOT clobber that. If the conditional update does not apply (the run is no
//     longer RUNNING), the watcher does nothing further — in particular it does
//     NOT tear the sandbox down (kill already did).
//   - Teardown only on win: StopSandbox is called only when the watcher won the
//     RUNNING->terminal transition, so resources are freed exactly once and a
//     run someone else killed is left alone.
//   - No silent abandonment: this is the run's only watcher, so a Wait error that
//     is not the daemon shutting down hands off to reconcileWatch rather than
//     returning — see the Wait-error branch. agentExecID (the id Exec returned,
//     "" for exec-less substrates) is what reconcileWatch probes for AGENT, not
//     merely container, liveness. ONE exception: runner.ErrExecNeverStarted is
//     not a transient probe error but a driver's proof the exec will never
//     reach a terminal state on its own — handing that off would have
//     reconcileWatch retry the same dead end forever, so it fails the run
//     directly instead (exec_started:false in the run.complete event).
func (s *Server) startCompletionWatcher(runID uuid.UUID, ref, agentExecID string) {
	if s.cfg.Runner == nil {
		return
	}
	base := s.cfg.BaseCtx
	if base == nil {
		base = context.Background()
	}
	go func() {
		if !s.completionWatcherOwnsRun(base, runID) {
			return
		}

		// Contain a panic in the detached watcher (e.g. a driver Wait bug) so it
		// can't crash the daemon; record it for forensics (mirrors reconcileWatch).
		defer func() {
			if r := recover(); r != nil {
				s.recordAudit(base, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.complete",
					runID.String(), "failure", mustJSON(map[string]any{"panic": fmt.Sprintf("%v", r)})))
			}
		}()
		// Hold the run's watcher lease while this goroutine is its watcher, so no
		// other replica's sweep adopts a run that is already being watched — and so
		// one does adopt it if this process dies mid-Wait (reconcile.go).
		stopLease := s.holdRunWatcherLease(base, runID)
		defer stopLease()

		exitCode, werr := s.cfg.Runner.Wait(base, ref)
		if werr != nil {
			if errors.Is(werr, runner.ErrExecNeverStarted) {
				// NOT a transient probe error: the driver has already proven
				// the agent exec will never reach a terminal state on its own
				// (e.g. a k8s ephemeral container stuck on a hard Waiting
				// Reason). Handing this off to reconcileWatch below would
				// have it retry the identical dead end forever, so this run
				// is failed directly through the normal terminal tail —
				// exactly one run.complete failure event, carrying
				// exec_started:false so probeFailureDetail (site_config_probe.go)
				// can tell "the task never ran" from "it ran but its own
				// completion accounting failed".
				data := map[string]any{"exec_started": false, "error": auditStep(base, auditStepWaitAgentExec, werr, slog.String("run_id", runID.String()))}
				ctx, unlock, locked := s.lockRunEnd(base, runID, endHoldDedicated) // through the tail's computer folder pass
				if !locked {
					s.finishRunOutput(base, runID)
					return
				}
				defer unlock()
				applied, uerr := s.casRunStateHeld(ctx, runID, types.RunRunning, types.RunFailed)
				if uerr != nil {
					data["error"] = auditStep(ctx, auditStepMarkRunComplete, uerr, slog.String("run_id", runID.String()))
					s.recordAuditHeld(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.complete",
						runID.String(), "failure", mustJSON(data)))
					return
				}
				if !applied {
					// Already terminal (e.g. killed concurrently) — nothing further to
					// do, but this process may hold the tail the winner does not.
					heldCall(ctx, killCascadeTimeout, func(ctx context.Context) { s.finishRunOutput(ctx, runID) })
					return
				}
				// Stamped before the run.complete row below, so a reader of that row finds it.
				s.stampNeverStartedHint(ctx, runID, werr)
				s.finalizeRunTail(ctx, runID, ref, "run.complete", "failure", data)
				return
			}
			// Audit the watcher's exit for forensics either way.
			s.recordAudit(base, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.complete",
				runID.String(), "failure", mustJSON(map[string]any{"error": auditStep(base, auditStepWaitAgentExec, werr, slog.String("run_id", runID.String()))})))
			if base.Err() != nil {
				// Shutdown / daemon stopping: leave the run as-is for the next boot's
				// ReconcileOnBoot to observe. Forcing a state change here would
				// false-fail a healthy run the restart is about to re-adopt.
				return
			}
			// NOT shutdown. Driver.Wait gives up on the FIRST probe error, so one
			// docker API blip errors every in-flight Wait while the agents keep
			// working — and this is the run's ONLY watcher (one per dispatch, never
			// respawned). A transient probe error is NOT "the run finished": returning
			// here strands a RUNNING run with a live sandbox and un-revoked
			// credentials, with no other writer to finalize it. A kill, by contrast,
			// already set the terminal state, so the handoff below is a no-op for it.
			// Hand off to the watcher that already tolerates bounded probe errors and
			// then finalizes + revokes + tears down (reconcile.go).
			s.reconcileWatch(base, runID, ref, agentExecID)
			return
		}

		// Map exit code to terminal state: 0 => COMPLETED, non-zero => FAILED.
		terminal := types.RunCompleted
		outcome := "success"
		if exitCode != 0 {
			terminal = types.RunFailed
			outcome = "failure"
		}

		// A run its lease ended is KEPT with its agent stopped on purpose: that
		// stop is what ended this Wait, and finalizing here would tear down the
		// files the run is kept for. The end marks the run before it stops the
		// agent, so this read always sees it. A read that fails twice leaves the run RUNNING: this
		// watcher's lease then lapses, and the stale-watcher sweep (sweepRunWatchers) re-derives it
		// through reconcileFinalize, which reads whether it is kept. Never a finalize that could not tell.
		// The run's lock is held from this read through the tail's computer folder pass (lockRunEnd).
		ctx, unlock, locked := s.lockRunEnd(base, runID, endHoldDedicated)
		if !locked {
			s.finishRunOutput(base, runID) // the agent exited: its tail is this process's either way
			return
		}
		defer unlock()
		cur, gerr := s.getRunHeld(ctx, runID)
		if gerr != nil {
			select {
			case <-time.After(completionWatcherReadRetryDelay):
			case <-ctx.Done():
			}
			cur, gerr = s.getRunHeld(ctx, runID)
		}
		if gerr != nil {
			slog.WarnContext(ctx, "wardynd: completion watcher could not read its run at the agent's exit; leaving it RUNNING for the stale-watcher sweep to re-derive",
				slog.String("run_id", runID.String()), slog.Int("exit_code", exitCode), slog.Any("err", gerr))
			return
		}
		if runIsKept(cur) {
			return
		}
		// KILLED-race guard: transition ONLY from RUNNING. If a kill/stop already
		// moved the run to a terminal state, applied is false and we leave it be.
		// The exit the run stores is the one this end saw, moved with the state in one write: never a driver's
		// stand-in, and never the code Wardyn gives an agent whose kernel policy was lost (kernelEnforceLostExit),
		// which is its own and has its own reason. exit is nil too when the policy record cannot be read.
		exit, lost := s.agentExitOf(ctx, runID, exitCode)
		applied, uerr := s.casRunStateExitHeld(ctx, runID, types.RunRunning, terminal, exit)
		if uerr != nil {
			s.recordAuditHeld(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.complete",
				runID.String(), "failure", mustJSON(map[string]any{
					"exit_code": exitCode, "error": auditStep(ctx, auditStepMarkRunComplete, uerr, slog.String("run_id", runID.String())),
				})))
			return
		}
		if !applied {
			// Run already terminal (e.g. KILLED by a user mid-run). The kill path
			// already tore the sandbox down; only this process's tail is left, and
			// finishing it is a no-op when the winner already did.
			heldCall(ctx, killCascadeTimeout, func(ctx context.Context) { s.finishRunOutput(ctx, runID) })
			return
		}
		// We won the RUNNING->terminal transition, so this is the authoritative end
		// of the run. Run the shared terminal tail: audit run.complete, cascade the
		// kill-switch revocation ("including failure"), free the sandbox (auditing
		// a failed teardown), and settle the workspace/record run. The boot
		// reconciler runs the IDENTICAL sequence via finalizeRunTail. A non-zero exit
		// carries no reason of its own; the agent's recording may (noteModelAccessFromRecording), else the driver's (stampAgentExitHint).
		data := map[string]any{"exit_code": exitCode, "state": terminal}
		if lost {
			data["reason"] = reasonKernelEnforceLost
		}
		if terminal == types.RunFailed {
			heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.noteModelAccessFromRecording(ctx, runID) })
			if exit != nil {
				heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.stampAgentExitHint(ctx, runID, ref, agentExecID, exitCode) })
			}
		}
		s.finalizeRunTail(ctx, runID, ref, "run.complete", outcome, data)
	}()
}

// completionWatcherOwnsRun reports whether the completion watcher should watch the run. A local run on a
// runner is not this watcher's: runner completion is generation-bound durable evidence, the receipt worker
// owns the transition, and Wait or reconcile must not race its CAS. A run that cannot be read after one retry
// is left to the lease sweep, with a warning. With no store every run is the watcher's.
func (s *Server) completionWatcherOwnsRun(base context.Context, runID uuid.UUID) bool {
	if s.cfg.Store == nil {
		return true
	}
	run, err := s.cfg.Store.GetRun(base, runID)
	if err != nil { // one more read, after a short pause, before the 90 s lease sweep has to finish the run
		select {
		case <-time.After(completionWatcherReadRetryDelay):
		case <-base.Done():
		}
		run, err = s.cfg.Store.GetRun(base, runID)
	}
	if err != nil {
		slog.WarnContext(base, "wardynd: completion watcher not started; the lease sweep will finish the run",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	}
	return run.Placement != types.PlacementLocal || run.RunnerID == nil
}

// casRunState is the one place this package issues a run's state CAS: it delegates to
// Store.UpdateRunStateIf and, when the transition BOTH won and NEWLY landed
// terminal, counts it for /metrics. Every state change (dispatch claim,
// completion watcher, kill, failAndRevoke, boot reconcile, compose reclaim)
// routes through here, so the counter cannot drift the way a per-call-site
// increment would — add new transitions here, not around it. The one exception
// is the idle reaper's RUNNING->STOPPED CAS, which is issued outside this
// package and is counted in CancelTerminalRunApprovals instead. The !from guard
// keeps handleKillRun's supported KILLED→KILLED re-kill retry from counting
// the same run twice. An end of a RUNNING run holds the run's start lock around the CAS alone (FenceRunStarts), so
// it never lands between a command start's last read and the start.
func (s *Server) casRunState(ctx context.Context, runID uuid.UUID, from, to types.RunState) (bool, error) {
	return s.casRunStateExit(ctx, runID, from, to, nil)
}

// casRunStateExit is casRunState for an end that saw the agent's exit, which the move stores with it (updateRunStateIfExit).
func (s *Server) casRunStateExit(ctx context.Context, runID uuid.UUID, from, to types.RunState, exit *int) (bool, error) {
	release := func() {}
	if from == types.RunRunning && to.IsTerminal() {
		release = s.FenceRunStarts(ctx, runID)
	}
	applied, err := s.updateRunStateIfExit(ctx, runID, from, to, exit)
	release()
	s.runStateMoved(runID, from, to, applied)
	return applied, err
}

// runStateMoved is casRunState's count and notice for a transition a store call made (applied).
func (s *Server) runStateMoved(runID uuid.UUID, from, to types.RunState, applied bool) {
	if applied && to.IsTerminal() && !from.IsTerminal() {
		s.metrics.runTerminal(to)
	}
	if applied {
		s.runEvents.moved(runID, from, to)
		s.runTraceRootUndispatched(runID, from, to)
		// A run that held a slot in its pool has freed it: a waiting run may start.
		if to.IsTerminal() && !from.IsTerminal() && from != types.RunQueued {
			s.kickQueue()
		}
	}
}

// stopSandboxOrAudit tears a dispatch-created sandbox down and RECORDS a failed
// teardown under `action`. Silence is not an option at these sites: each one
// lands the run terminal immediately afterwards (KILLED by the racing kill, or
// FAILED via failAndRevoke), and ReconcileOnBoot skips terminal runs
// (reconcile.go), so a swallowed StopSandbox error abandons a live/routable
// container — plus its proxy sidecar, which resolved the injected credential
// VALUES into memory at startup, and RevokeRun only denies FUTURE mints —
// forever with no record. Mirrors the teardown_error audit reconcileFinalize and
// the completion watcher already emit. Reports whether the sandbox was observed
// gone, so a caller may fail closed on a teardown it cannot confirm.
func (s *Server) stopSandboxOrAudit(ctx context.Context, runID uuid.UUID, ref, action string) bool {
	if s.cfg.Runner == nil || ref == "" {
		return true
	}
	return s.teardownOrAudit(ctx, runID, ref, action, s.cfg.Runner.StopSandbox)
}

// teardownOrAudit is stopSandboxOrAudit with the teardown verb given.
func (s *Server) teardownOrAudit(ctx context.Context, runID uuid.UUID, ref, action string, teardown func(context.Context, string) error) bool {
	return s.teardownOrAuditStep(ctx, runID, ref, action, auditStepStopSandbox, teardown)
}

// teardownOrAuditStep is teardownOrAudit with the step its failure row's teardown_error names.
func (s *Server) teardownOrAuditStep(ctx context.Context, runID uuid.UUID, ref, action, step string, teardown func(context.Context, string) error) bool {
	serr := teardownUnlessLost(ctx, ref, teardown)
	if serr == nil {
		return true
	}
	if s.auditFirstTeardownFailure(ctx, runID, action, serr) {
		// The row gets a bound of its own (settleAfterTeardown), not the stop's: a stop cut at its caller's bound is
		// exactly the failure this row records, and it is written once per process.
		settleAfterTeardown(ctx, func(ctx context.Context) {
			s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", action,
				ref, "failure", mustJSON(map[string]any{
					"sandbox_ref": ref, "teardown_error": auditStep(ctx, step, serr, slog.String("run_id", runID.String())),
				})))
		})
	}
	return false
}

// revokeRunCascade performs the identity + broker revocation half of the
// kill-switch cascade for a run: it deny-lists the run token
// (Identity.RevokeRun) and revokes any minted broker credentials
// (Broker.RevokeRun). Both are nil-safe and best-effort; an error is audited as run.revoke/failure and
// returned so durable receipt cleanup can retry, but a pending run PAT revoke alone (the PAT sweep's) is not.
// It is shared by handleKillRun and the completion watcher so EVERY terminal
// transition revokes (matching the documented cascade-on-every-stop promise).
func (s *Server) revokeRunCascade(ctx context.Context, runID uuid.UUID) error {
	marked := s.markRevokeOwed(ctx, runID)
	data := s.revokeRunSteps(ctx, runID)
	if len(data) > 0 && s.revokeRowDue(ctx, runID) {
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.revoke", runID.String(), "failure", mustJSON(lifecycle.WithFailedSteps(data))))
	}
	if _, pending := data["pat_revoke_pending"]; len(data) == 0 || (pending && len(data) == 1) {
		s.settleRevokeOwed(ctx, runID, marked, ctx.Err() != nil)
		return ctx.Err()
	}
	s.settleRevokeOwed(ctx, runID, marked, true)
	return fmt.Errorf("run revoke incomplete: %v", data)
}

// RevokeStoppedRun is revokeRunCascade for the idle reaper (cmd/wardynd's
// lifecycleStopper), the one terminal writer outside this package. It runs the
// same steps and returns what failed or is still pending, keyed as the cascade's
// run.revoke row is, without auditing it: the reaper writes that row itself
// from the map it is handed. An empty map is a clean revoke.
func (s *Server) RevokeStoppedRun(ctx context.Context, runID uuid.UUID) map[string]string {
	marked := s.markRevokeOwed(ctx, runID)
	out := map[string]string{}
	for k, v := range s.revokeRunSteps(ctx, runID) {
		out[k] = fmt.Sprint(v)
	}
	s.settleRevokeOwed(ctx, runID, marked, len(out) > 0 || ctx.Err() != nil)
	return out
}

// revokeRunSteps is the cascade's work, unaudited: every step runs, each on a bound of its own (revokeStep), and
// each failure (or the count of PATs still unrevoked) is returned under its key.
func (s *Server) revokeRunSteps(ctx context.Context, runID uuid.UUID) map[string]any {
	data := map[string]any{}
	if s.cfg.Identity != nil {
		if rerr := revokeStep(ctx, func(ctx context.Context) error { return s.cfg.Identity.RevokeRun(ctx, runID) }); rerr != nil {
			data["identity_error"] = auditStep(ctx, auditStepRevokeIdentity, rerr, slog.String("run_id", runID.String()))
		}
	}
	if s.cfg.Broker != nil {
		if berr := revokeStep(ctx, func(ctx context.Context) error { return s.cfg.Broker.RevokeRun(ctx, runID) }); berr != nil {
			data["broker_error"] = auditStep(ctx, auditStepRevokeBroker, berr, slog.String("run_id", runID.String()))
		}
	}
	if perr := revokeStep(ctx, func(ctx context.Context) error { return s.dropRunProxyConfig(ctx, runID) }); perr != nil {
		data["proxy_config_error"] = auditStep(ctx, auditStepDropProxyConfig, perr, slog.String("run_id", runID.String()))
	}
	macGUIEnvForget(runID)
	_ = revokeStep(ctx, func(ctx context.Context) error { s.revokeRunPATs(ctx, runID, adoPATRevokeRunEnd); return nil })
	s.kickRunResidentErase(ctx, runID)
	if st, ok := s.cfg.Store.(store.RunPATStore); ok {
		lctx, lcancel := context.WithTimeout(ctx, revokeStepBound)
		rows, err := st.ListUnrevokedRunPATs(lctx, store.RunPATFilter{RunID: runID})
		lcancel()
		if err != nil {
			data["pat_revoke_check_error"] = auditStep(ctx, auditStepCheckRunTokens, err, slog.String("run_id", runID.String()))
		} else if len(rows) > 0 {
			data["pat_revoke_pending"] = len(rows)
		}
	}
	return data
}

// CancelTerminalRunApprovals is cancelRunApprovals' exported seam for the THIRD
// terminal writer: cmd/wardynd's idle reaper (lifecycleStopper.StopRun) is the
// then-only writer of RunState=STOPPED, it lives outside this package, and before
// this it ran the revoke half of the cascade and none of the approval half — so
// an idle-stopped run's PENDING approvals sat in the queue until the 24h
// ExpireStale sweep, logged "nobody answered" rather than "the run stopped",
// and stayed decidable (an `always` approve replayed into the workspace
// allowlist for a sandbox that is gone). One helper, three callers; the reason
// is still read back from the run row, so the reaper passes nothing it could
// get wrong. It is also the reaper's one call into this package after it wins
// RUNNING->STOPPED, so the idle stop reaches the run's event feed; the run's
// credentials are revoked by RevokeStoppedRun, which the reaper calls next.
func (s *Server) CancelTerminalRunApprovals(ctx context.Context, runID uuid.UUID) {
	s.cancelStoppedRun(ctx, runID, func() { s.runEvents.idleStopped(runID) })
}

// CancelMaxAgeStoppedRunApprovals is CancelTerminalRunApprovals for a stop at
// WARDYN_RUN_MAX_AGE: the same cascade, but the feed ends with ended{STOPPED}
// alone, since the run was stopped for its age, not for being idle.
func (s *Server) CancelMaxAgeStoppedRunApprovals(ctx context.Context, runID uuid.UUID) {
	s.cancelStoppedRun(ctx, runID, func() { s.runEvents.moved(runID, types.RunRunning, types.RunStopped) })
}

func (s *Server) cancelStoppedRun(ctx context.Context, runID uuid.UUID, emit func()) {
	// The reaper's CAS does not go through casRunState, so the stop is counted and frees its slot here.
	s.metrics.runTerminal(types.RunStopped)
	s.kickQueue()
	emit()
	s.cancelRunApprovals(ctx, runID)
}

// terminalCancelReason is the reason string stamped on a cancelled approval and
// on its audit row: "run_killed", "run_completed", "run_failed", "run_stopped",
// "run_ended" (the lease ran out: kept, or torn down at its end or after the
// grace), "run_lost" (its sandbox was lost to a reboot or an outage), or (for an archived row, or a state the read could not resolve)
// "run_terminated" — never a guess that names the wrong transition.
func (s *Server) terminalCancelReason(ctx context.Context, runID uuid.UUID) string {
	if s.cfg.Store == nil {
		return "run_terminated"
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		return "run_terminated"
	}
	if run.LostReason != "" && run.State != types.RunKilled {
		if run.LostReason == types.LostEnded {
			return "run_ended"
		}
		return "run_lost"
	}
	switch run.State {
	case types.RunKilled:
		return "run_killed"
	case types.RunCompleted:
		return "run_completed"
	case types.RunFailed:
		return "run_failed"
	case types.RunStopped:
		return "run_stopped"
	default:
		return "run_terminated"
	}
}

// finalizeRunTail runs the terminal-transition side effects shared by the live
// completion watcher (startCompletionWatcher) and the boot reconciler
// (reconcileFinalize), AFTER the caller has won the CAS into terminal state:
//
//  1. success audit under `action`/`outcome` with the caller's `data`
//     (run.complete{exit_code,state} for the watcher, run.reconcile{to,reason}
//     for the reconciler);
//  2. the kill-switch revoke cascade (deny the run token + broker creds), so
//     EVERY terminal transition revokes, per the docs' revoke-on-every-stop,
//     followed by the approval half of the same cascade (cancelRunApprovals):
//     a PENDING approval of a run that has ended is a control that cannot
//     function, so it is moved to CANCELLED rather than left in the queue;
//  3. best-effort sandbox teardown — a failed StopSandbox is audited under the
//     same `action` (the caller's `data` plus teardown_error) because the run is
//     now terminal, so no future boot reconciles the abandoned container;
//  4. workspace + record-run settlement (both idempotent).
//
// Extracting the sequence keeps the two finalize paths from silently diverging:
// a new terminal concern is added here once instead of hand-copied. The two
// callers still own their distinct CAS + error handling upstream (the watcher
// CASes from RUNNING and audits its own uerr; the reconciler reads current state
// first and slogs) — only the post-CAS tail is shared.
func (s *Server) finalizeRunTail(ctx context.Context, runID uuid.UUID, ref, action, outcome string, data map[string]any) {
	s.finalizeRunTailOrdered(ctx, runID, ref, action, outcome, data, false, false)
}

// finalizeRunTailOrdered is finalizeRunTail. The run's output is finalised
// (run_output_final.go) after the revoke cascade and before StopSandbox, so the
// seconds of drain never extend a live credential; finishAfterStop moves it
// after StopSandbox, for a caller that CASed a possibly still-running run to
// KILLED (reclaimProbeRun), whose process has not exited yet. gracefulStop is
// a caller that is stopping a live sandbox into STOPPED itself (the lease
// end): an interactive run's pane is then snapshotted, after the revocations
// and before StopSandbox.
func (s *Server) finalizeRunTailOrdered(ctx context.Context, runID uuid.UUID, ref, action, outcome string, data map[string]any, finishAfterStop, gracefulStop bool) {
	heldCall(ctx, heldStoreCallBound, func(ctx context.Context) {
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", action,
			runID.String(), outcome, mustJSON(data)))
	})
	_ = s.finalizeRunEffects(ctx, runID, ref, action, data, finishAfterStop, gracefulStop)
}

// failAndRevoke transitions a run from `from` to FAILED and, if that CAS won, runs
// the credential revoke cascade — so a run that dies on ANY create/dispatch failure
// path has its minted identity + broker credentials revoked, not merely its state
// flipped. Every terminal transition must revoke (the documented cascade-on-every-
// stop promise); previously only the completion watcher, kill, and reconciler did,
// leaving the create/dispatch FAILED paths leaking a live run token + broker
// creds. Revoke runs only when THIS transition won, so a concurrent kill that
// already moved the run is not double-handled.
// hint is the operator-facing one-line reason surfaced under the FAILED badge;
// it is persisted (best-effort, run.FailureHint) only when THIS transition
// won, so a concurrent kill that legitimately moved the run first is never
// annotated with a failure reason it did not have. "" leaves the column empty
// (a clean FAILED-by-nonzero-exit carries its exit code instead).
// It reports whether this transition won.
func (s *Server) failAndRevoke(ctx context.Context, runID uuid.UUID, from types.RunState, hint string) bool {
	applied, err := s.casRunStateEnding(ctx, runID, from, types.RunFailed)
	if err != nil {
		// "The compensator itself failed" is categorically different from
		// applied==false ("a concurrent kill legitimately won") and must not collapse
		// into it: nobody else will write this run's terminal state, so it strands
		// non-terminal with un-revoked credentials until the next boot reconciles it.
		slog.ErrorContext(ctx, "wardynd: failAndRevoke CAS failed, run may be stranded",
			slog.String("run_id", runID.String()), slog.String("from_state", string(from)), slog.Any("err", err))
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.fail",
			runID.String(), "failure", mustJSON(map[string]any{"from": string(from), "error": auditStepFailRun})))
		return false
	}
	if applied {
		s.failedRunEffects(ctx, runID, from, hint)
	}
	return applied
}

// failedRunEffects is what a won transition to FAILED owes, in order: the hint, the revoke cascade, the
// run's approvals when it had reached RUNNING, and its output. failAndRevoke and the queue's failStaleStart
// call it only after their own transition won, so a run another writer ended is never handled twice.
func (s *Server) failedRunEffects(ctx context.Context, runID uuid.UUID, from types.RunState, hint string) {
	// The cascade is conditional on `from`, and the condition is load-bearing.
	//
	// from == RUNNING: CASCADE. This path is NOT only the create side.
	// runs_dispatch.go fails a run with from=RunRunning three times
	// AFTER the STARTING->RUNNING CAS — the exec-less BYOI refusal, a failed
	// `agent-run --selftest` (up to 2 minutes of a vendor image's own
	// entrypoint), and a failed task Exec — and by then the sandbox and the
	// proxy sidecar are UP, so an egress_domain approval can already be
	// PENDING. Skipping the cascade there left the operator's queue holding a
	// dead question for up to 24h, expiring as "nobody answered" rather than
	// "the run failed".
	//
	// from != RUNNING: EXEMPT, and still pinned by a negative test. Before the
	// run reaches RUNNING no approval can exist: the broker raises a credential
	// approval only from a mint the sandbox asks for, and the egress/tool
	// approvals come from the proxy sidecar and the toolgate, neither of which
	// is running yet. Cascading there would be one list-all-PENDING read per
	// failed dispatch that can only ever find nothing.
	//
	// The census of transitions that can strand an approval is four:
	// finalizeRunTail's (the completion watcher, the boot reconciler, the
	// probe reclaim and the lease's stopKeptRun all route through it),
	// handleKillRun's, lifecycleStopper.StopRun's RUNNING->STOPPED in
	// cmd/wardynd (which reaches the cascade through
	// CancelTerminalRunApprovals below — an idle-stopped run is typically idle
	// BECAUSE its agent is parked on a wait_for_review hold), and this one on
	// its RUNNING arm. TestTerminalRunStateWriterCensus (cmd/wardynd) freezes
	// them so a new writer reds instead of silently stranding.
	if hint != "" {
		// Optional-interface, not a core Store method (mirrors RunWatcherLeaser):
		// the ~30 test doubles that embed store.Store never implement it, so a
		// core method would nil-panic in every one that reaches this path. The
		// real PG store implements it; a double that wants to observe the hint
		// declares the method and is picked up here.
		if setter, ok := s.cfg.Store.(runFailureHintSetter); ok {
			if herr := setter.SetRunFailureHint(ctx, runID, hint); herr != nil {
				slog.WarnContext(ctx, "wardynd: could not persist run failure hint",
					slog.String("run_id", runID.String()), slog.Any("err", herr))
			}
		}
	}
	s.revokeRunCascade(ctx, runID)
	if from == types.RunRunning {
		s.cancelRunApprovals(ctx, runID)
	}
	s.FinishRunOutput(ctx, runID)
}

// stampNeverStartedHint keeps the driver's reason (a k8s Waiting reason and message) in the run's own failure
// hint, as a launch failure's is: the run.complete row says only which step failed.
func (s *Server) stampNeverStartedHint(ctx context.Context, runID uuid.UUID, werr error) {
	setter, ok := s.cfg.Store.(runFailureHintSetter)
	if !ok {
		return
	}
	if herr := setter.SetRunFailureHint(ctx, runID, execNeverStartedHint+werr.Error()); herr != nil {
		slog.WarnContext(ctx, "wardynd: could not persist the never-started run failure hint",
			slog.String("run_id", runID.String()), slog.Any("err", herr))
	}
}

// execNeverStartedHint opens the failure hint of a run whose agent exec the driver proved would never start
// (runner.ErrExecNeverStarted), in the shape of a launch failure's hint. The probe tells it from a launch
// failure's by this opening: this run's run.complete row is still to come when its hint is already there.
const execNeverStartedHint = "The agent process never started in the sandbox: "

// runFailureHintSetter is the OPTIONAL store capability failAndRevoke uses to
// persist a run's FailureHint. Kept off the core store.Store interface on
// purpose — see the assertion site above.
type runFailureHintSetter interface {
	SetRunFailureHint(ctx context.Context, id uuid.UUID, hint string) error
}

// handleKillRun is the kill-switch: it cascades in a FIXED order — WIN the KILLED
// terminal CAS first, THEN runner teardown, identity revocation, broker credential
// revocation — then audits run.kill. The order matters: winning the CAS first means
// a kill that loses it revokes nothing, so it can never strip a still-live run's
// credentials; once the transition is ours we tear the sandbox down (so it cannot
// use a credential it holds) and deny any future mints (identity + broker). A CAS
// lost to a move between live states is re-read and tried again (killLiveRun);
// only a run that ended under the kill answers 409.
//
// Idempotency / terminal guard: a run in a NON-KILLED terminal state
// (COMPLETED/FAILED/STOPPED/ARCHIVED) is NOT re-killed — blindly writing KILLED
// would corrupt that recorded outcome — so we 409 without touching state, the
// runner, or the cascade. An already-KILLED run is the EXCEPTION: its
// first kill may have failed a teardown/revoke step (the honest fail-loud path
// marks KILLED but reports the failure and advises a retry), so a re-kill must
// re-run the idempotent KillSandbox + revoke cascade to actually free the
// orphaned sandbox/credentials. Re-writing KILLED->KILLED is a value no-op.
func (s *Server) handleKillRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	// Owner, admin or the service identity's sponsor: a member killing a run they
	// did not create gets the same 404 a missing run would.
	run, ok := s.getRunAuthorizedBy(w, r, id, s.ownsRunOrSponsorOrAdmin)
	if !ok {
		return
	}

	// Terminal guard: do not clobber a NON-KILLED already-ended run. A KILLED run
	// is exempt — re-killing re-runs the idempotent teardown/revoke cascade so a
	// first kill whose teardown failed can still free the sandbox + credentials
	//. COMPLETED/FAILED/STOPPED/ARCHIVED still 409 (writing KILLED would
	// corrupt the recorded outcome).
	if isTerminalRunState(run.State) && run.State != types.RunKilled {
		writeErrorReason(w, http.StatusConflict, reasonRunKillAlreadyTerminal,
			"run is already terminal (state="+string(run.State)+"); not re-killing")
		return
	}
	// ?not_started=true is the console's cancel of a run that has not started, whose confirm says nothing was set
	// up: it ends a run that is still QUEUED and refuses one that has moved on, rather than tear down a live sandbox.
	notStarted := r.URL.Query().Get("not_started") == "true"

	// Run the teardown/revocation cascade and the terminal state write on a
	// context DETACHED from the request: once a kill begins it must complete even
	// if the client disconnects, or a half-applied kill could strand a live token
	// or a running sandbox. Read the principal from the request first.
	killerType, killer := actorFromRequest(r)
	cascadeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	cascadeCtx = withKillConfirm(cascadeCtx)
	if run.State == types.RunKilled {
		markKillRepeat(cascadeCtx)
	}

	applied, killData, serr := s.killLiveRun(cascadeCtx, run, killerType, killer, notStarted)
	if errors.Is(serr, errKillRunStarted) {
		writeErrorReason(w, http.StatusConflict, reasonRunKillStarted, "run has started; a cancel of a run that has not started does not end it")
		return
	}
	if serr != nil {
		writeServerError(w, r, "update run state", serr)
		return
	}
	if !applied {
		// The run ended between our read and our write (a concurrent terminal
		// transition, or another kill). Report the conflict WITHOUT revoking: the
		// outcome it recorded stands.
		writeErrorReason(w, http.StatusConflict, reasonRunKillStateChanged,
			"run state changed concurrently; not overwriting with KILLED")
		return
	}

	if len(killData) > 0 {
		s.recordAudit(cascadeCtx, s.auditEvent(&id, types.ActorSystem, "wardynd", "run.revoke",
			id.String(), "failure", mustJSON(lifecycle.WithFailedSteps(killData))))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"id":     id,
			"state":  types.RunKilled,
			"errors": slices.Sorted(maps.Keys(killData)), // step names only; the text is in the run.revoke row
			"reason": reasonInternalError,
			"error":  "run marked KILLED but one or more teardown/revocation steps failed; the run may not be fully contained — retry the kill",
		})
		return
	}

	s.writeKillAccepted(cascadeCtx, w, run)
}

// killCASAttempts bounds handleKillRun's re-reads: one per forward move a live run can make under the
// kill (QUEUED->PENDING->STARTING->RUNNING) and the attempt that lands.
const killCASAttempts = 4

// killLiveRun is killRunCascade for a person's kill: a CAS lost to a move between live states (a queue
// promotion, a dispatch claim, the sandbox coming up) is re-read and claimed from the state the run now
// holds, sandbox ref included, because the run the caller asked to end is still live. A run that ended
// under the kill, or that another kill took, is left as it is: applied is false and nothing is revoked.
// With notStarted, a run read in any state but QUEUED (or KILLED, a cancel already done) is refused with
// errKillRunStarted, before its first claim and after each lost one: a promotion that wins the CAS is never
// followed into the run it started.
func (s *Server) killLiveRun(ctx context.Context, run types.AgentRun, killerType types.ActorType, killer string, notStarted bool) (bool, map[string]any, error) {
	for attempt := 1; ; attempt++ {
		if notStarted && run.State != types.RunQueued && run.State != types.RunKilled {
			return false, nil, errKillRunStarted
		}
		applied, killData, err := s.killRunCascade(ctx, run, killerType, killer, nil)
		if err != nil || applied || attempt == killCASAttempts {
			return applied, killData, err
		}
		if run, err = s.cfg.Store.GetRun(ctx, run.ID); err != nil || isTerminalRunState(run.State) {
			return false, nil, err
		}
	}
}

// errKillRunStarted is killLiveRun's refusal of a cancel of a run that has not started, once the run has.
var errKillRunStarted = errors.New("run has started")

// killRunCascade is the kill itself, with no HTTP in it: the CAS, the approval
// cancellation, the runner teardown, both revocations and the run.kill row, in
// the fixed order handleKillRun's doc comment states. EXTRACTED so the server
// has a kill it can call on its own behalf — supersedeCallerLoginRuns
// (harnesscred_supersede.go) ends a person's older sign-in sandbox when they
// start a new one — rather than a second, drifting copy of a cascade whose
// ORDER is the security property.
//
// It is claimKillTransition then killTeardownTail, called back to back UNDER
// ONE SHARED context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
// — the same single killCascadeTimeout budget the undivided cascade always
// gave the whole kill, claim and teardown together. Establishing it once here,
// rather than letting each half detach+bound itself, is deliberate: a caller
// that reaches both halves through THIS function (handleKillRun) must see the
// exact same 30s window it always had, not two. Callers that reach the halves
// SEPARATELY — supersedeOneLoginRun claims synchronously and later runs
// killTeardownTail on its own detached goroutine — establish their own
// bound at each call site instead; see their own doc comments.
//
// Returns whether the KILLED transition was ours (a lost CAS is `false`, with
// nothing torn down) and the per-step error map, so the caller decides what a
// partial cascade means for IT: the handler answers 500 with a run.revoke row,
// the supersede logs and proceeds — a new sign-in must not be blocked because
// the old run's revoke failed.
func (s *Server) killRunCascade(ctx context.Context, run types.AgentRun, killerType types.ActorType, killer string, extra map[string]any) (bool, map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	// A kill not the kept machine's owner's marks it for delete in the claim itself (kept_machine_delete.go).
	applied, intent, serr := s.claimKill(ctx, run, killerType, killer)
	if serr != nil {
		return false, nil, serr
	}
	if !applied {
		return false, nil, nil
	}
	killData := s.killTeardownTail(ctx, run, killerType, killer, extra, true)
	s.finishKeptMachineKill(ctx, intent)
	return true, killData, nil
}

// claimKillTransition is the CLAIM half of the kill cascade: it wins the
// KILLED compare-and-swap and cancels the run's pending approvals — the two
// steps that free the run's max_concurrent_runs slot and silence a queue a
// human may be looking at. Nothing here can block on the runner or a
// credential provider, so it is cheap enough to run SYNCHRONOUSLY on a request
// path.
//
// Split out so supersedeOneLoginRun (harnesscred_supersede.go) can claim the
// KILLED transition inline — its three-attempt CAS re-read loop needs to see
// whether THIS attempt landed before deciding whether to retry — while handing
// the slow half (killTeardownTail: KillSandbox, both revocations, the
// run.kill row) to a tracked goroutine. Moving the CAS out of this half would
// re-open the quota race the supersede exists to close: the concurrency slot
// is not free until this returns applied==true.
//
// Takes ctx AS GIVEN — it does not detach or bound it itself. killRunCascade
// wraps ONE shared context.WithTimeout(context.WithoutCancel(ctx),
// killCascadeTimeout) around this call and killTeardownTail's together (its
// own doc comment); supersedeOneLoginRun, which calls this alone, wraps its
// own per-attempt bound at its call site — the login supersede runs on the
// launch POST's own context, and a person closing that tab mid-launch must
// not cancel a CAS that has already started.
//
// Returns whether the KILLED transition was ours (a lost CAS is `false`, with
// nothing else touched).
func (s *Server) claimKillTransition(ctx context.Context, run types.AgentRun) (bool, error) {
	return s.claimKillTransitionWith(ctx, run, func() (bool, error) { return s.casRunState(ctx, run.ID, run.State, types.RunKilled) })
}

// claimKillTransitionWith is claimKillTransition with cas making the KILLED transition (claimKill's
// also marks a kept machine for delete).
func (s *Server) claimKillTransitionWith(ctx context.Context, run types.AgentRun, cas func() (bool, error)) (bool, error) {
	// Win the terminal transition first. Revoking before this CAS meant a
	// kill that then LOST the CAS to a concurrent dispatch forward-transition
	// (PENDING->STARTING) had already revoked the run's credentials — leaving a live
	// RUNNING run with dead creds behind a silent 409. Own the KILLED transition
	// first; only then tear down + revoke what is now unambiguously ours. Conditional
	// from the (non-terminal) state we read, so a completion watcher winning
	// RUNNING->COMPLETED is not clobbered. A re-kill of an already-KILLED run still
	// CASes KILLED->KILLED (applied), re-running the idempotent teardown.
	applied, serr := cas()
	if serr != nil {
		return false, serr
	}
	if !applied {
		return false, nil
	}
	// A STARTING run has no sandbox_ref yet, so the teardown tail cannot reach
	// its half-built sandbox: stop the create instead, and its own rollback
	// removes what it made. A no-op for a run that is not creating.
	s.cancelCreate(run.ID)
	// Approvals: the transition is unambiguously ours, so the run's outstanding
	// questions are cancelled here — BEFORE teardown, because a PENDING approval
	// is the one piece of this cascade a human is looking at, and after the CAS
	// for the same reason revocation is (a kill that lost the CAS must not touch
	// a still-live run). Kill does NOT route through finalizeRunTail, so this is
	// the second call site of one function.
	s.cancelRunApprovals(ctx, run.ID)
	return true, nil
}

// killTeardownTail is the TEARDOWN half of the kill cascade, run only after
// claimKillTransition has already won the KILLED transition: the runner
// teardown, both revocations, the run.kill audit row, and the
// workspace/record settlement. `extra` rides the run.kill row's DATA and is
// deliberately NOT merged into the returned error map: outcome is computed
// from the errors ALONE, so a supersede's `reason` cannot make a clean kill
// audit as a failure (and conjure a run.revoke row for a run that was torn
// down correctly).
//
// Takes ctx AS GIVEN — it does not detach or bound it itself; the CALLER
// does, and has to: once a kill has been claimed this must finish even if the
// caller's own context dies, or a half-applied kill strands exactly what a
// kill exists to remove — past the CAS the row reads KILLED while KillSandbox
// is cancelled, retrying bails on ctx.Done() without revoking the identity,
// and the run.kill row itself fails to write. Nothing on the ordinary paths
// revisits that state: the idle reaper lists RUNNING and the next supersede
// selects non-terminal runs only. What does come back to it is
// sweepOrphanedSandboxes (reconcile.go), at boot and every undispatchedGrace:
// it tears down a terminal run's labelled containers, but writes no run.kill
// row and revokes nothing — refuseTerminalRun (internal_live_run.go) is what
// shuts every /internal door to the stranded token meanwhile. killRunCascade wraps
// ONE shared context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
// around this call and claimKillTransition's together, so handleKillRun's
// synchronous cascade keeps the single 30s budget it always had; its
// post-cascade run.revoke row needs a live context regardless, which the
// caller's own WithoutCancel already guarantees. supersedeOneLoginRun instead
// runs this alone, on a goroutine tracked by goBackground (server.go) with its
// own detach+bound, so the sign-in POST does not wait for it and an orderly
// shutdown still does.
// killTeardownTail takes one more choice from its caller: queuedOK
// says a sandbox kill queued for an offline runner (runner.ErrPendingOnRunner)
// is a clean teardown, applied when the runner reconnects, rather than a failed
// step. A person's kill and the lifetime kill record the sandbox stop as queued:
// a retry would only find the same queued action, the run's identity is revoked
// here, and the runner's receipt is audited as runner.action.apply (contained) or
// runner.action.refuse. The login supersede still reads it as a failure.
func (s *Server) killTeardownTail(ctx context.Context, run types.AgentRun, killerType types.ActorType, killer string, extra map[string]any, queuedOK bool) map[string]any {
	id := run.ID
	if run.State == types.RunQueued || killWasQueued(ctx) {
		return s.killQueuedTail(ctx, run, killerType, killer, extra)
	}
	killData := map[string]any{}
	queued, confirming := false, false
	// (2) Runner teardown (immediate). Idempotent on a gone sandbox.
	var kerr error
	if s.cfg.Runner != nil && run.SandboxRef != "" {
		kerr = s.cfg.Runner.KillSandbox(ctx, run.SandboxRef)
		if kerr == nil {
			markKillStopped(ctx) // a person's kill: the sandbox and its proxy are confirmed stopped
		} else {
			if queuedOK && errors.Is(kerr, runner.ErrPendingOnRunner) {
				queued = true
			} else if queuedOK && errors.Is(kerr, runner.ErrTeardownConfirming) && markKillConfirming(ctx) {
				confirming = true // a person's kill, pods terminating: no failure, and the ref stays
			} else {
				killData["runner_error"] = auditStep(ctx, auditStepKillSandbox, kerr, slog.String("run_id", id.String()))
			}
		}
	}
	s.endRunMCPSandboxes(ctx, id, mcpEndKilled) // outside the ref guard: a run killed before its ref was set may hold some
	s.lostCuts.Delete(id)
	// The revokes below get their own window, opened after the teardown wait: a slow sandbox kill can
	// use the whole kill deadline, and the revokes must not inherit what is left of it.
	revokeCtx, revokeCancel := context.WithTimeout(context.WithoutCancel(ctx), killRevokeTimeout)
	defer revokeCancel()
	// The revoke is owed from here until step (4) leaves neither error behind; a worker on every replica
	// retries it meanwhile, whether or not the run still holds a sandbox.
	marked := s.markRevokeOwed(revokeCtx, id)
	// (3) Identity revocation: deny every (current+future) token for the run. A
	// bounded retry guards against a transient store error leaving the run's
	// JWT-SVID valid (until its <=1h TTL) while the kill is reported as success.
	// Nil-guarded like revokeRunCascade/healthz: an embedding without an Identity
	// provider must not panic mid-cascade (after the KILLED CAS + KillSandbox but
	// before the audit) — the revoke step is simply skipped.
	if s.cfg.Identity != nil {
		if rerr := retrying(revokeCtx, func() error { return s.cfg.Identity.RevokeRun(revokeCtx, id) }); rerr != nil {
			killData["identity_error"] = auditStep(ctx, auditStepRevokeIdentity, rerr, slog.String("run_id", id.String()))
		}
	}
	// (4) Broker credential revocation (best-effort; audits per minted jti).
	if s.cfg.Broker != nil {
		if berr := retrying(revokeCtx, func() error { return s.cfg.Broker.RevokeRun(revokeCtx, id) }); berr != nil {
			killData["broker_error"] = auditStep(ctx, auditStepRevokeBroker, berr, slog.String("run_id", id.String()))
		}
	}
	_, identityFailed := killData["identity_error"]
	_, brokerFailed := killData["broker_error"]
	s.settleRevokeOwed(revokeCtx, id, marked, identityFailed || brokerFailed)
	// (5) The run's stored proxy config (#1176) has nothing left to rebuild.
	if perr := s.dropRunProxyConfig(revokeCtx, id); perr != nil {
		killData["proxy_config_error"] = auditStep(ctx, auditStepDropProxyConfig, perr, slog.String("run_id", id.String()))
	}
	macGUIEnvForget(id)
	// (6) Its Azure DevOps personal access tokens (best-effort; the sweep retries),
	// and the erase of any value its runner holds resident, as revokeRunCascade does.
	s.revokeRunPATs(revokeCtx, id, adoPATRevokeKill)
	s.kickRunResidentErase(revokeCtx, id)
	// (7) Its output, on a tracked goroutine: the drain barrier and the write
	// never delay the kill's answer, and the sandbox is already gone.
	s.finishRunOutputDetached(ctx, id, run.SandboxRef)

	// Honest outcome: the kill-switch is the central governance control and
	// the audit log is the system of record. If ANY teardown/revocation step
	// failed, the run is marked KILLED but a minted token may still be valid until
	// its TTL or the sandbox may still be live — so we must NOT report success.
	// Emit run.kill with the TRUE outcome plus a distinct run.revoke/failure
	// event, and return 500 so the operator/CLI retries instead of believing the
	// run is contained.
	outcome := "success"
	if len(killData) > 0 {
		outcome = "failure"
	}
	data := make(map[string]any, len(killData)+len(extra))
	maps.Copy(data, killData)
	maps.Copy(data, extra)
	if queued {
		data["sandbox_stop"] = "queued"
	} else if confirming {
		data["sandbox_stop"] = "confirming"
	}
	if kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm); ok {
		data["elapsed_ms"] = time.Since(kc.start).Milliseconds() // a person's kill: the request to this row
	}
	// On revokeCtx, not ctx: a slow kill leaves ctx expired, and the audit row and the reconciles below
	// would then write and read nothing. It is detached and already bounded, and it shares the
	// revokes' window so the tail's worst case stays killCascadeTimeout + killRevokeTimeout.
	rctx, kev := killReceiptOf(revokeCtx, s.auditEvent(&id, killerType, killer, "run.kill", id.String(), outcome, mustJSON(data)))
	s.recordAudit(rctx, kev)

	// A killed workspace run still settles its workspace: verify/scan runs get
	// the no-result reconcile; a record run's kill IS the normal "Done recording"
	// for interactive mode (which has no completion watcher), so capture here.
	s.reconcileWorkspaceRun(revokeCtx, id)
	s.reconcileRecordRun(revokeCtx, id)
	// A confirmed kill leaves the ref meaning nothing: clear it, after reconcileRecordRun, which reads the ref
	// to tell a sandbox that never started from an empty capture (reconcileRecordRun in workspace_run.go).
	if kerr == nil && !queued && s.cfg.Runner != nil && run.SandboxRef != "" {
		if c, ok := s.cfg.Store.(sandboxRefRetainingClearer); ok {
			if c.ClearSandboxRefRetaining(revokeCtx, id) == nil {
				s.reclaimRunImageAfterTeardown(revokeCtx, id)
			}
		}
	}

	return killData
}

// sandboxRefRetainingClearer is the one store method the kill tail's ref clear needs, asked for on its own
// as store.RevokeOwed is. store.PG satisfies it, so the clear in production is the retaining clear
// clearSandboxRef also takes there. store.Store does not carry it, so a test fake that embeds a nil
// store.Store does not satisfy it and its kill skips the clear instead of calling through a nil interface.
type sandboxRefRetainingClearer interface {
	ClearSandboxRefRetaining(ctx context.Context, runID uuid.UUID) error
}

var _ sandboxRefRetainingClearer = store.PG{}

// killCascadeTimeout bounds a detached kill cascade. The teardown and both
// revocations are a handful of store/runner calls; 30s is the generous bound the
// kill route has always applied, kept as one name now that two callers share it.
const killCascadeTimeout = 30 * time.Second

// killRevokeTimeout is the window the kill's revokes, its run.kill audit row and its workspace
// reconciles share after the sandbox teardown, whatever the teardown used of killCascadeTimeout: a slow
// kubelet wait must not squeeze them. backgroundShutdownBudget counts it.
const killRevokeTimeout = 15 * time.Second
