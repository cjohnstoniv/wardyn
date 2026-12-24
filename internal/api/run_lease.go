// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The lease (long-holds design rev 4, §2.1, RL-3). A run with an end
// (AgentRun.EndsAt) is warned at 24 h, 1 h and 10 min before it, and at the end
// it stops and is KEPT (a Background task is instead KILLED, reason end_reached,
// and a run still live at its lifetime_cap_at is KILLED max_lifetime_reached:
// lifetimeEndDue): approvals cancelled, broker credentials revoked, the
// agent and the proxy stopped, so it has no network while its files
// stay for Config.EndedRunGrace. The grace running out tears it down. The run
// identity is deliberately not revoked, because a run-wide revoke would also
// refuse the fresh token a later revive mints. The old token is refused
// instead: the /internal liveness gate and renew both refuse a kept run
// (refuseTerminalRun, #1176), and a revive retires it by its jti.

// endingSoonThresholds are the warning points before a run's end, smallest
// first so the first one a run is inside is the closest.
var endingSoonThresholds = []time.Duration{10 * time.Minute, time.Hour, 24 * time.Hour}

// dayWarningMinLease is how long a lease must be for the 24-hour warning: a
// one-day run warned a day ahead is warned at its start.
const dayWarningMinLease = 48 * time.Hour

// sweepRunLeases is one pass of the lease over every RUNNING run that has an
// end or is kept. Every write it makes to the store is a conditional UPDATE or
// state CAS, so each warning, end and teardown still happens once. Re-asserting
// a kept run's stop is not a store write: it runs under the run's
// cross-replica lock (locks.go), against a revive of the same run on any replica.
func (s *Server) sweepRunLeases(ctx context.Context) error {
	leaser, ok := s.cfg.Store.(store.RunLeaser)
	if !ok || s.cfg.Runner == nil {
		return nil
	}
	runs, err := leaser.ListLeasedRuns(ctx)
	if err != nil {
		return err
	}
	listed := make(map[uuid.UUID]bool, len(runs))
	for _, run := range runs {
		listed[run.ID] = true
		s.leaseRun(ctx, leaser, run)
	}
	// A run the sweep no longer lists (torn down, killed) needs no entry.
	for _, m := range []*sync.Map{&s.leaseEnded, &s.containmentFailed, &s.containmentPending, &s.renewalRefused} {
		m.Range(func(id, _ any) bool {
			if !listed[id.(uuid.UUID)] {
				m.Delete(id)
			}
			return true
		})
	}
	return nil
}

// leaseRun acts on one run under the same bound reconcileFinalize uses, so one
// wedged sandbox cannot stall the sweep for every other run.
func (s *Server) leaseRun(ctx context.Context, leaser store.RunLeaser, run types.AgentRun) {
	ctx, cancel := context.WithTimeout(ctx, reconcileFinalizeTimeout)
	defer cancel()
	now, err := s.dbNow(ctx) // every decision below is about times the database stamped or compares
	if err != nil {
		return // nothing is killed, ended, stopped, warned or renewed; the next sweep reads the clock again
	}
	if reason, due := lifetimeEndDue(run, now); due {
		s.killRunAtLifetime(ctx, run, reason, now)
		return
	}
	run, renewing := s.renewServiceLease(ctx, leaser, run, now)
	switch {
	case run.LostAt != nil && run.LostReason == types.LostGone:
		// endGoneRun's mark landed and its end did not (a failed write, or an end moved between its
		// read and its CAS): end it from this pass's fresher row. Revive never claims a gone run.
		s.stopKeptRun(ctx, leaser, run, types.RunFailed, "run.lost", map[string]any{"reason": string(types.LostGone), "kept": false})
		s.noteGoneRunHint(ctx, run.ID)
	case run.LostAt != nil:
		ended := run.LostReason == types.LostEnded
		if until, ok := s.keptUntil(run); ok && !now.Before(until) {
			action, data := "run.ended.expired", map[string]any{
				"ended_at": run.LostAt, "grace_sec": int64(s.cfg.EndedRunGrace.Seconds()),
			}
			if !ended {
				action, data = "run.lost.expired", map[string]any{
					"lost_at": run.LostAt, "reason": string(run.LostReason), "ends_at": run.EndsAt,
					"grace_sec": int64(s.cfg.EndedRunGrace.Seconds()),
				}
			}
			s.stopKeptRun(ctx, leaser, run, types.RunStopped, action, data)
			return
		}
		// A revive clears the lost mark before it starts the new proxy, and this pass listed the run before then: a stale row must
		// neither stop that proxy nor revoke the revived run's broker. So the pass takes the run's lock, which a revive holds from
		// its claim to its settle, and re-reads the row under it, holding it through the runner call below. The stop is decided
		// from that re-read: an end moved before it (the end edit writes under this lock too) keeps the agent running. It never
		// waits: a run whose lock is held is skipped and retried next pass. The expiry teardown above is retried the same way, and a
		// run cannot dodge it by being revived again and again: a revive is refused a claim past the expiry (reviveExpiryDue), and
		// a hold past keptEndHoldOffLimit is cut by forceKeptStop. The busy mark covers the instant between a revive's mark and its lock.
		ctx, unlock, ok := s.tryLockRunOp(ctx, run.ID)
		if !ok {
			s.forceUnkeptHeld(ctx, leaser, run)
			return
		}
		defer unlock()
		if _, busy := s.reviving.Load(run.ID); busy {
			return
		}
		cur, err := s.cfg.Store.GetRun(ctx, run.ID)
		if err != nil || cur.LostAt == nil {
			return
		}
		run, ended = cur, cur.LostReason == types.LostEnded
		// Re-assert the stop every pass: a crash between the claim and the
		// stop would otherwise leave a kept run with its proxy and broker
		// credentials up. The broker revoke writes a row per credential, so it
		// succeeds once per process (a crash shows up as a restart), and a failed
		// one is tried again only leaseRevokeTries times in all.
		if n, seen := s.leaseEnded.Load(run.ID); !seen || (n != 0 && n.(int) < leaseRevokeTries) {
			s.revokeKeptRunBroker(ctx, run.ID)
		}
		cut := s.lostCutOf(ctx, run.ID, *run.LostAt) // read under the run's lock, before the stop it confirms
		if ended {
			_, err = s.endSandbox(ctx, run)
		} else {
			err = s.stopLostSandbox(ctx, run)
		}
		if err == nil {
			s.confirmLostCut(ctx, run.ID, cut)
		}
		if errors.Is(err, runner.ErrEndUnsupported) {
			// The substrate cannot keep a sandbox, for good: tear the run down
			// as the first pass would have.
			if ended {
				s.stopKeptRun(ctx, leaser, run, types.RunStopped, "run.ended", map[string]any{
					"kept": false, "end_error": auditEndError(ctx, run.ID, auditStepEndSandbox, err), "ended_at": run.LostAt,
				})
			} else {
				s.stopKeptRun(ctx, leaser, run, types.RunFailed, "run.lost", map[string]any{
					"kept": false, "lost_error": auditEndError(ctx, run.ID, auditStepStopLost, err), "reason": string(run.LostReason),
				})
			}
			return
		}
		// Any other failure is the daemon failing, and a teardown would fail
		// on the same daemon, so it is retried next pass.
		s.settleContainment(ctx, leaser, run, err)
	case run.EndsAt == nil:
	case !now.Before(*run.EndsAt):
		s.endRun(ctx, leaser, run, now)
	case renewing:
		// A service renewal keeps alive is not warned (renewServiceLease).
	default:
		s.warnRunEnding(ctx, leaser, run, now)
	}
}

// lifetimeEndDue says whether a run is to be KILLED by the lease now, and why
// (no-end runs design, O2-A and O3-A). A run at or past lifetime_cap_at is
// KILLED max_lifetime_reached, Background or Interactive, unless its own end
// already kept it: a run kept at an earlier end keeps its files grace. A
// Background task whose end time comes before its cap is KILLED end_reached at
// that end (strictly before the cap; an end at the cap is the maximum). An
// Interactive run, and a run launched by an older client (no stored
// experience), is kept at its end exactly as before. A Background run kept after
// an outage (lost_reason 'outage') is killed end_reached at its end like any
// Background run; only a run its OWN end kept is left to its grace. Reason follows the run's
// own end and cap, never the sweep's lateness, so a late sweep still says which
// came first.
func lifetimeEndDue(run types.AgentRun, now time.Time) (types.RunEndReason, bool) {
	if run.LostAt != nil && run.LostReason == types.LostEnded {
		return "", false
	}
	endedFirst := run.BackgroundOnly() && run.EndsAt != nil &&
		(run.LifetimeCapAt == nil || run.EndsAt.Before(*run.LifetimeCapAt))
	switch {
	case run.LifetimeCapAt != nil && !now.Before(*run.LifetimeCapAt):
		if endedFirst {
			return types.RunEndEndReached, true
		}
		return types.RunEndMaxLifetimeReached, true
	case endedFirst && !now.Before(*run.EndsAt):
		return types.RunEndEndReached, true
	}
	return "", false
}

// lifetimeStatusDetail is the status_detail a run KILLED at its end or its
// maximum carries; projectStatusDetail reads the reason back out as status_reason.
func lifetimeStatusDetail(reason types.RunEndReason) string { return "lifetime: " + string(reason) }

// killRunAtLifetime KILLS a run at its end or its maximum lifetime. The state
// and the reason are written by ONE compare-and-set, so a KILLED run never reads
// without its reason; a lost CAS (a person's kill, a completion) changes
// nothing and tears nothing down. The rest is the ordinary kill teardown,
// attributed to system/wardynd: approvals cancelled, sandbox killed, identity
// and broker credentials revoked. A sandbox on an offline self-hosted runner
// is a pending kill, applied when the runner reconnects; the run is KILLED at
// the org at once either way.
func (s *Server) killRunAtLifetime(ctx context.Context, run types.AgentRun, reason types.RunEndReason, now time.Time) {
	if s.cfg.Store == nil {
		return
	}
	// Once claimed, the teardown must finish whatever the sweep's own bound says.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	applied, err := s.fenced(ctx, run.ID, func() (bool, error) {
		return s.cfg.Store.KillRunAtLifetimeIf(ctx, run.ID, reason, lifetimeStatusDetail(reason), now)
	})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: killing a run at its lifetime failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if !applied {
		return
	}
	s.metrics.runTerminal(types.RunKilled)
	s.runEvents.moved(run.ID, types.RunRunning, types.RunKilled)
	s.cancelRunApprovals(ctx, run.ID)
	extra := map[string]any{"reason": string(reason), "ends_at": run.EndsAt, "lifetime_cap_at": run.LifetimeCapAt}
	if run.LifetimeCapSource != "" {
		// The same labels run.create writes (design §7); the stored source is a
		// token, so the pool's name is read from the pool the run was admitted into.
		extra["source"] = endSourceLabel(run.LifetimeCapSource, s.runPoolName(ctx, run))
	}
	s.killTeardownTail(ctx, run, types.ActorSystem, "wardynd", extra, true)
}

// endRun ends a run at its end. The claim (MarkRunEnded) comes first so two
// replicas never both end it, and so the run is already marked kept when its
// agent stops — the completion watcher reads that and leaves the run alone
// instead of finalizing it. Fails closed: when the sandbox cannot be kept (no
// grace, or a substrate that cannot keep one) the run is stopped and torn down
// outright. A stop that fails any other way keeps the run with its containment
// unresolved for the re-assert to retry (#1060), never a teardown on the same
// failing daemon.
func (s *Server) endRun(ctx context.Context, leaser store.RunLeaser, run types.AgentRun, now time.Time) {
	applied, err := s.fenced(ctx, run.ID, func() (bool, error) { return leaser.MarkRunEnded(ctx, run.ID, now) })
	if err != nil {
		slog.WarnContext(ctx, "wardynd: marking a run ended failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if !applied {
		return
	}
	// A run kept after its end no longer holds its pool's slot: a waiting run may start.
	s.kickQueue()
	// The mark just landed in the store, at now — set it on our copy too (as
	// run_lost.go's loseRun already does at its own claim), so a fall-through to
	// stopKeptRun below compares StopKeptRunIf against the SAME mark the row now
	// carries, not the pre-claim (nil) one it read before MarkRunEnded.
	run.LostAt, run.LostReason = &now, types.LostEnded
	cut := s.lostCutOf(ctx, run.ID, now) // the cut the mark opened, confirmed only by an end that succeeds
	data := map[string]any{"ends_at": run.EndsAt}
	// A target known not to keep an ended sandbox is not asked to; the run is stopped instead. Known
	// here means an online runner or a local executor: for an offline runner the facts are unknown,
	// and its substrate answers the end itself (ErrEndUnsupported once the runner said it cannot keep).
	keeps, known := s.endKeepsRunTarget(ctx, run)
	if known && !keeps && s.endKeepsRun(run) {
		data["end_error"] = runner.ErrEndUnsupported.Error()
	}
	if keeps || !known {
		wipeFailed, err := s.endSandbox(ctx, run)
		if err == nil {
			s.confirmLostCut(ctx, run.ID, cut)
		}
		if !errors.Is(err, runner.ErrEndUnsupported) {
			// Cancel/revoke only once the run is sure to be kept: on
			// ErrEndUnsupported this falls through to stopKeptRun, whose
			// finalizeRunTail already runs the full cascade — calling it here
			// too would revoke the broker credentials twice (a row per
			// credential) on every substrate whose SandboxEnder answers it.
			s.cancelRunApprovals(ctx, run.ID)
			s.revokeKeptRunBroker(ctx, run.ID)
			s.endRunMCPSandboxes(ctx, run.ID, mcpEndEnded) // the run is kept: its MCP servers go with their secrets
			outcome := "success"
			if err != nil {
				data["end_error"], data["containment"], outcome = err.Error(), "unresolved", "failure"
				s.noteContainmentFailure(ctx, leaser, run.ID, err)
			}
			if wipeFailed != "" {
				data["aws_cache_wipe"], data["aws_cache_wipe_reason"] = "failed", wipeFailed
			}
			data["kept"] = true
			data["kept_until"] = now.Add(s.cfg.EndedRunGrace)
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.ended",
				run.ID.String(), outcome, mustJSON(data)))
			return
		}
		data["end_error"] = auditEndError(ctx, run.ID, auditStepEndSandbox, err)
	}
	data["kept"] = false
	s.stopKeptRun(ctx, leaser, run, types.RunStopped, "run.ended", data)
}

// endKeepsRun is whether endRun may keep run past its end, its files kept for
// the grace: the runner can end a sandbox, there is a grace, and the run has a
// sandbox. A router whose target for the run cannot keep one is told apart by
// endKeepsRunTarget, which endRun and the warning ahead of the end ask; when no
// fact settles it, the end itself answers (runner.ErrEndUnsupported).
func (s *Server) endKeepsRun(run types.AgentRun) bool {
	_, canKeep := s.cfg.Runner.(runner.SandboxEnder)
	return canKeep && s.cfg.EndedRunGrace > 0 && run.SandboxRef != ""
}

// endKeepsRunTarget is endKeepsRun ahead of the end, for a router as well
// (runner.TargetInspector): a router is always a SandboxEnder, and keeps the
// run only when the target holding it does. That target is the run's runner,
// its pool executor, or else whichever executor placed it, known only when
// every executor gives the same answer. known is false when no fact settles it.
func (s *Server) endKeepsRunTarget(ctx context.Context, run types.AgentRun) (keeps, known bool) {
	if !s.endKeepsRun(run) {
		return false, true
	}
	if _, router := s.targetInspector(); !router {
		return true, true
	}
	switch {
	case run.RunnerID != nil:
		f, ok := s.runnerFacts(*run.RunnerID)
		return f.KeepsEnded, ok
	case run.RunnerPoolExecutor != "":
		f, ok := s.executorFacts(ctx, run.RunnerPoolExecutor)
		return f.KeepsEnded, ok
	}
	ex, ok := s.cfg.Runner.(interface{ Executors() []string })
	if !ok {
		return false, false
	}
	names := ex.Executors()
	for i, name := range names {
		f, ok := s.executorFacts(ctx, name)
		if !ok || (i > 0 && f.KeepsEnded != keeps) {
			return false, false
		}
		keeps = f.KeepsEnded
	}
	return keeps, len(names) > 0
}

// endSandbox is the runner half of the end. The caller has checked the runner
// is a SandboxEnder, or is re-asserting an end that already passed that check.
// A kept end whose AWS cache wipe failed (runner.ErrAWSCacheWipeFailed) is a
// successful end: its reason comes back as wipeFailed, for the run.ended row.
func (s *Server) endSandbox(ctx context.Context, run types.AgentRun) (wipeFailed string, err error) {
	ender, ok := s.cfg.Runner.(runner.SandboxEnder)
	if !ok {
		return "", runner.ErrEndUnsupported
	}
	return runner.SplitAWSCacheWipe(runner.EndSandboxCut(ctx, ender, run.SandboxRef))
}

// noteContainmentFailure records that a kept run's stop failed with err
// (#1060): containment_error is set or refreshed for the run page and the
// re-assert, and true means this process had not yet seen the failure, so the
// caller audits it. A failed write is retried by the next pass's re-assert.
func (s *Server) noteContainmentFailure(ctx context.Context, leaser store.RunLeaser, runID uuid.UUID, err error) bool {
	if serr := leaser.SetRunContainmentError(ctx, runID, err.Error()); serr != nil {
		slog.WarnContext(ctx, "wardynd: recording a kept run's unresolved containment failed",
			slog.String("run_id", runID.String()), slog.Any("err", serr))
	}
	_, seen := s.containmentFailed.LoadOrStore(runID, struct{}{})
	return !seen
}

// settleContainment is the re-assert's outcome (#1060). A failure keeps the
// run, never tears it down, and audits run.containment.reassert (failure) the
// first time this process sees it. A success clears a recorded
// containment_error and audits the resolution once: only the clear that
// found the error set writes the row.
func (s *Server) settleContainment(ctx context.Context, leaser store.RunLeaser, run types.AgentRun, err error) {
	data := map[string]any{"reason": string(run.LostReason)}
	if err != nil {
		// A stop queued on an offline runner (runner.ErrPendingOnRunner) answers
		// the same every pass until the runner reconnects: warn once, not every
		// pass. Any other error warns every time.
		quiet := false
		if errors.Is(err, runner.ErrPendingOnRunner) {
			_, quiet = s.containmentPending.LoadOrStore(run.ID, struct{}{})
		} else {
			s.containmentPending.Delete(run.ID)
		}
		if !quiet {
			slog.WarnContext(ctx, "wardynd: re-asserting a kept run's stop failed",
				slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
		if s.noteContainmentFailure(ctx, leaser, run.ID, err) {
			data["containment"], data["error"] = "unresolved", auditStepContainStop
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.containment.reassert",
				run.ID.String(), "failure", mustJSON(data)))
		}
		return
	}
	if _, was := s.containmentPending.LoadAndDelete(run.ID); was {
		slog.InfoContext(ctx, "wardynd: re-asserting a kept run's stop succeeded after its runner reconnected",
			slog.String("run_id", run.ID.String()))
	}
	s.containmentFailed.Delete(run.ID)
	if run.ContainmentError == "" {
		return
	}
	cleared, cerr := leaser.ClearRunContainmentError(ctx, run.ID)
	if cerr != nil {
		slog.WarnContext(ctx, "wardynd: clearing a kept run's resolved containment failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", cerr))
		return
	}
	if cleared {
		data["containment"] = "resolved"
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.containment.reassert",
			run.ID.String(), "success", mustJSON(data)))
	}
}

// stopKeptRun makes an ended or lost run terminal (STOPPED at its end or grace, FAILED when a lost run cannot be kept)
// through the shared terminal tail: the full revoke cascade, the approval cancel and the sandbox teardown. StopKeptRunIf
// replaces the plain state CAS here: it compares run's lost_at/lost_reason/ends_at atomically with the state guard, so a
// stale sweep row (read before a successful extension, a revive, or a fresher end landed) cannot win this destructive
// transition. state=RUNNING stays in the predicate, so a concurrent kill's outcome is preserved. Metrics counts this
// transition itself, mirroring casRunState, since it no longer routes through it.
//
// It holds the run's lock across the transition and the tail as an end hold (tryHoldRunEnd), or does nothing: a run whose
// lock is held, or whose server has every end hold taken, publishes no end through it and starts no pass, and the next
// pass retries. A busy refusal (a lock found held or every end hold taken, not a lock that could not be asked)
// keptEndHoldOffLimit past the run's due end is cut by forceKeptStop instead, which takes the same terminal claim without
// the lock and runs the tail with no pass back.
func (s *Server) stopKeptRun(ctx context.Context, leaser store.RunLeaser, run types.AgentRun, terminal types.RunState, action string, data map[string]any) {
	b := endHoldSweep
	if run.MachineKind.IsMacOSVM() {
		b += macOSVMTeardownBudget
	}
	lctx, unlock, ok, held := s.tryHoldRunEnd(ctx, run.ID, b)
	if !ok {
		if held {
			s.forceKeptStop(ctx, leaser, run, terminal, action, data)
		}
		return
	}
	defer unlock()
	ctx = lctx
	// Bounded, and settled like a held state write: a dispatch that resumes the run's kept machine stops it on a
	// context with no deadline.
	applied, err := heldWrite(ctx, func(ctx context.Context) (bool, error) {
		return leaser.StopKeptRunIf(ctx, run.ID, terminal, run.LostAt, run.LostReason, run.EndsAt)
	})
	applied, err = s.settleRunWrite(ctx, run.ID, types.RunRunning, terminal, applied, err)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: stopping a kept run failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if !applied {
		return
	}
	if terminal.IsTerminal() {
		s.metrics.runTerminal(terminal)
	}
	s.finalizeRunTailOrdered(ctx, run.ID, run.SandboxRef, action, "success", data, false, terminal == types.RunStopped)
}

// revokeRunBroker is revokeRunCascade's broker half alone, for the end: a kept
// run keeps its run identity so a revive can mint a fresh token under it. Its
// Azure DevOps personal access tokens go too; a revive's resolve creates one.
// It reports whether the broker revoked; a token left live has its own sweep.
func (s *Server) revokeRunBroker(ctx context.Context, runID uuid.UUID) bool {
	s.revokeRunPATs(ctx, runID, adoPATRevokeRunEnd)
	if s.cfg.Broker == nil {
		return true
	}
	if err := s.cfg.Broker.RevokeRun(ctx, runID); err != nil {
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.revoke",
			runID.String(), "failure", mustJSON(map[string]any{"broker_error": auditStep(ctx, auditStepRevokeBroker, err, slog.String("run_id", runID.String()))})))
		return false
	}
	return true
}

// leaseRevokeTries bounds a kept run's failing broker revoke, one try a lease
// pass: each writes a run.revoke failure row and may write a row per credential.
const leaseRevokeTries = 5

// revokeKeptRunBroker is revokeRunBroker for a run just kept, or kept with its
// last revoke failed, and notes the outcome in leaseEnded for the next pass.
func (s *Server) revokeKeptRunBroker(ctx context.Context, runID uuid.UUID) {
	failed := 0
	if !s.revokeRunBroker(ctx, runID) {
		n, _ := s.leaseEnded.Load(runID)
		failed, _ = n.(int)
		failed++
	}
	s.leaseEnded.Store(runID, failed)
}

// warnRunEnding emits run.ending_soon once per threshold per end. A pass that
// finds a run already inside several thresholds (a late sweep, a short lease)
// sends only the closest; MarkRunEndingSoon then refuses the wider ones.
func (s *Server) warnRunEnding(ctx context.Context, leaser store.RunLeaser, run types.AgentRun, now time.Time) {
	left := run.EndsAt.Sub(now)
	for _, threshold := range endingSoonThresholds {
		if left > threshold {
			continue
		}
		if threshold == 24*time.Hour && run.EndsAt.Sub(run.CreatedAt) <= dayWarningMinLease {
			return
		}
		applied, err := leaser.MarkRunEndingSoon(ctx, run.ID, *run.EndsAt, int(threshold.Seconds()))
		if err != nil {
			slog.WarnContext(ctx, "wardynd: recording a run's end warning failed",
				slog.String("run_id", run.ID.String()), slog.Any("err", err))
			return
		}
		if applied {
			// The files are kept for the grace only when the end KEEPS the run; one
			// the lifetime kill tears down at its end (Background, or an end at or
			// past the cap) has nothing kept (#2792), nor one endRun tears down at
			// once (#3510).
			// A router's answer is its target's fact; with no fact that names one
			// answer, the row says nothing rather than either guess.
			data := map[string]any{
				"ends_at":       run.EndsAt,
				"threshold_sec": int64(threshold.Seconds()),
				"left_sec":      int64(left.Seconds()),
			}
			if _, killed := lifetimeEndDue(run, *run.EndsAt); killed {
				data["files_kept_sec"] = int64(0)
			} else if keeps, known := s.endKeepsRunTarget(ctx, run); known {
				data["files_kept_sec"] = int64(0)
				if keeps {
					data["files_kept_sec"] = int64(s.cfg.EndedRunGrace.Seconds())
				}
			}
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.ending_soon",
				run.ID.String(), "success", mustJSON(data)))
		}
		return
	}
}

// runIsKept reports whether a run the lease ended, or one lost to a reboot or
// an outage (run_lost.go), is being kept. Its agent is stopped on purpose (or,
// for an outage, cut off from the network), so an agent-exit watcher must not
// finalize it: that would tear down the files it is kept for.
func runIsKept(run types.AgentRun) bool { return run.LostAt != nil }
