// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
)

// runWatcherSweeper re-runs the sweep every `every` until ctx ends (daemon
// shutdown). Panic-safe like the watchers it starts: a panic is contained per
// tick and logged at ERROR, and the next tick runs again (slow passes the panic
// cut short are still owed). The interval is a parameter only so tests can drive it fast.
func (s *Server) runWatcherSweeper(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	// Zero, so the FIRST tick runs the undispatched pass: it costs one extra
	// ListRuns per process and it retries a boot pass that failed on a transient
	// store error. After that the pass is rate-limited to its own slow cadence —
	// it is an unbounded full-table read whose eligibility only changes on the
	// undispatchedGrace timescale, so running it every sweep tick would be pure
	// waste.
	var lastUndispatched time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// Recover PER TICK, not once around the whole loop: a
			// store-driver edge that panics on ONE claimed row must not permanently
			// degrade adoption to boot-only for the process lifetime on the strength
			// of a single log line — the next tick simply tries again.
			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.ErrorContext(ctx, "wardynd: PANIC in run watcher sweep tick (contained; adoption continues next tick)",
							slog.Any("panic", r))
					}
				}()
				// One tick, recorded as the run_watcher sweep: the first sub-pass
				// error is the tick's, so an attempt that failed has no success, and a
				// follower's tick, which skips the leader's sub-passes, records its
				// attempt only (sweephealth.NotOwner).
				_ = s.cfg.SweepHealth.Tick(ctx, sweephealth.RunWatcher, func(ctx context.Context) error {
					return s.runWatcherTick(ctx, &lastUndispatched)
				})
			}()
		}
	}
}

// runWatcherTick is one pass of the run watcher sweep: the undispatched-run
// reconcile on its slow cadence, then every sub-pass that rides this tick. Each
// sub-pass runs whatever the others returned, and each error is logged as it
// happens; the first is returned, so one failing sub-pass keeps the tick from
// counting as a success.
func (s *Server) runWatcherTick(ctx context.Context, lastUndispatched *time.Time) error {
	var first error
	pass := func(what string, err error) {
		if err == nil {
			return
		}
		slog.WarnContext(ctx, "wardynd: "+what, slog.Any("err", err))
		if first == nil {
			first = err
		}
	}
	// The slow passes, in this order, on the undispatchedGrace cadence. Each keeps its own retry bit
	// (slowPassRetry): a pass that failed is run again on the next tick, alone, and the ones that succeeded
	// wait for the cadence.
	slow := []struct {
		what string
		run  func() error
	}{
		{"undispatched run reconcile", func() error { return s.finalizeUndispatchedRuns(ctx) }},
		// A claim whose launch died before its run row was written: no run end will release it.
		{"stranded run claim release", func() error { return s.releaseStrandedRunClaims(ctx) }},
		// Same slow cadence as the undispatched pass (both are unbounded
		// full-table reads whose eligibility only changes on the
		// undispatchedGrace timescale), and AFTER it, so a just-finalized
		// ref-empty run's leaked containers are swept the same tick.
		// ponytail: no separate ticker — piggy-backing this cadence keeps
		// one ContainerList per grace period (plus a retry per tick while it fails), free next to what it reclaims.
		{"orphaned sandbox sweep", func() error { return s.sweepOrphanedSandboxes(ctx) }},
		{"terminal run proxy config purge", func() error { return s.purgeTerminalRunProxyConfigs(ctx) }},
		{"asserted runner subject purge", func() error { return s.purgeAssertedRunnerSubjects(ctx) }},
	}
	now := s.cfg.Now()
	due := now.Sub(*lastUndispatched) >= undispatchedGrace
	if due {
		*lastUndispatched = now
	}
	retry := s.slowPassRetry.Load()
	if due {
		retry |= 1<<len(slow) - 1 // every pass is owed until it succeeds
	}
	// Stored on unwind too: a pass that panics (the sweeper contains it per tick) leaves itself and every
	// pass after it owed, so the next tick runs them rather than waiting a grace.
	defer func() { s.slowPassRetry.Store(retry) }()
	for i, p := range slow {
		bit := uint32(1) << i
		if retry&bit == 0 {
			continue
		}
		err := p.run()
		if err == nil {
			retry &^= bit
		}
		pass(p.what, err)
	}
	pass("run watcher sweep", s.sweepRunWatchers(ctx))
	// A tightened profile reaches its live runs on this cadence,
	// before the lease reads their ends.
	pass("run limits re-clamp", s.sweepRunLimits(ctx))
	// The lease rides this cadence too (an end is a minute late at worst); a forced end's unconfirmed stop is retried after it.
	pass("run lease sweep", s.sweepRunLeases(ctx))
	pass("forced stop retry", s.sweepForcedStops(ctx))
	// A child run whose parent ended any other way is ended here, after the lease so a parent ending this tick counts.
	pass("orphan child run end", s.sweepOrphanChildRuns(ctx))
	// An identity minted for a run whose row was refused is revoked again until a revoke succeeds.
	pass("owed identity revoke retry", s.sweepPendingIdentityRevokes(ctx))
	// An elevation past its end already counts for nothing; the sweep deletes its row and audits the end.
	pass("elevation expiry", s.sweepExpiredElevations(ctx))
	// And the pause, after the lease so a run ending this tick is
	// not frozen first; its backstop resumes a run whose request
	// closed without a writer calling approvalClosed.
	pass("run pause sweep", s.sweepRunPauses(ctx))
	// A service's health, read from the state file its supervisor keeps. The read is
	// never presence, so it does not hold a run past an idle wall.
	pass("service health sweep", s.sweepServiceHealth(ctx))
	// Each repository clone's outcome, read once from the file the launcher writes (#3159). A hint, never presence.
	pass("clone status sweep", s.sweepCloneStatus(ctx))
	// What each run's launcher installed from the drives it asked agent config of, read once (run_agent_config_status.go).
	pass("agent config status sweep", s.sweepAgentConfigStatus(ctx))
	// A sign-in whose run ended, whose window passed, or whose end failed.
	pass("desktop sign-in sweep", s.sweepDesktopSignins(ctx))
	// A VM's pause whose run ended with the agent still paused writes its row here.
	pass("ended desktop pause sweep", s.sweepEndedDesktopVMPauses(ctx))
	// And the recording hold of a pause whose run ended with no desktop connection left, on every
	// replica: each holds its own.
	pass("ended desktop recording pause sweep", s.sweepEndedDesktopRecordingPauses(ctx))
	// A run whose token lapsed loses its proxy within a tick.
	pass("lapsed run token sweep", s.sweepLapsedRunTokens(ctx))
	// A proxy start whose report did not arrive by its deadline loses its proxy within a tick.
	pass("proxy start deadline sweep", s.sweepOverdueProxyStarts(ctx))
	// Azure DevOps personal access tokens, on their own slower clock.
	pass("run personal access token sweep", s.sweepRunPATs(ctx))
	// Unclaimed runners that outlived their 24h wait.
	pass("lapsed unclaimed runner sweep", s.sweepLapsedRunners(ctx))
	// Ended runs' runner_resident values, erased by the runners this replica
	// holds; on every replica, after the passes above that end runs.
	pass("runner resident erase sweep", s.sweepResidentErase(ctx))
	// Ended runner runs' retirements, one step each; on every replica, as
	// each step is one transaction under the run lock.
	pass("runner retirement producer", s.produceRunnerRetirements(ctx))
	// Support grants: lapsed, expired and run-over ones end, each end no route audited gets its one row, and
	// this replica's audit window is re-read.
	pass("support grant sweep", s.sweepSupportGrants(ctx))
	// Member drive deletes left held on a Docker volume or a Kubernetes claim, retried by the leader only: the
	// substrate is reachable from every replica, and each attempt is audited.
	pass("held member drive delete retry", s.sweepHeldMemberDriveDeletes(ctx))
	return first
}
