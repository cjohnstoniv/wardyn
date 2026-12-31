// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Watcher-lease timings (agent_runs.watcher_heartbeat, migration 0027).
// A live watcher refreshes its lease every watcherHeartbeatInterval; a lease
// silent for watcherLeaseStaleAfter (three missed heartbeats) is presumed dead
// and claimable; every replica looks for those every watcherSweepInterval. So a
// run orphaned by a pod that never comes back is adopted within stale+sweep
// (~2.5 min) by whichever replica is alive — during which its sandbox simply
// keeps running, which is why the window is generous rather than tight.
const (
	watcherHeartbeatInterval = 30 * time.Second
	watcherLeaseStaleAfter   = 90 * time.Second
	watcherSweepInterval     = 60 * time.Second
	// strandedDispatchGrace is how long the sweep waits, after it claims a run whose start is unfinished, for a
	// dispatcher that is still alive to stamp the lease again: over two watcherHeartbeatIntervals, so one missed
	// stamp does not end a live start, and under watcherLeaseStaleAfter, so no other sweep claims the run meanwhile.
	strandedDispatchGrace = 75 * time.Second
)

// watcherOwner identifies THIS control-plane process in agent_runs.watcher_owner.
// Forensics only — which replica adopted a run. The mutual exclusion is the
// claim UPDATE itself, never this value, so it needs no coordination: hostname
// (the pod name under k8s) plus a per-process uuid, because two processes can
// share a hostname.
var watcherOwner = func() string {
	host, _ := os.Hostname()
	return host + "/" + uuid.NewString()
}()

// ImageBuildSweeper is an OPTIONAL capability an ImageBuilder may additionally
// implement: a boot-time sweep that force-removes build containers orphaned
// by a crashed or restarted wardynd process. It is a separate interface
// (rather than a fourth ImageBuilder method) because api must stay
// target-agnostic — the concrete envbuild package is docker-tagged, so this
// is checked via type assertion in sweepOrphanedBuilds below, the same
// optional-capability pattern as store.RunWatcherLeaser. An ImageBuilder that
// doesn't implement it (nil, a test fake, or a future non-docker target) is
// simply never swept.
type ImageBuildSweeper interface {
	SweepOrphanedBuilds(ctx context.Context) error
}

// SandboxOrphanSweeper is an OPTIONAL capability a Runner may implement: a
// label-keyed sweep of sandbox containers whose run row no longer owns them.
// A crash BETWEEN CreateSandbox and SetSandboxRef (runs_dispatch.go) leaves the
// per-run agent/proxy containers + network running under a run row with an EMPTY
// sandbox_ref — and every ref-keyed teardown (reconcileOrphanedSandbox,
// SweepTerminalSandboxes) skips a ref-empty row, so those containers leak across
// every reboot, untracked. This sweep finds them by the wardyn.run-id
// label the substrate stamps and tears down any whose run isOrphan, past the
// minAge dispatch grace. Checked by type assertion (like ImageBuildSweeper) so
// api stays target-agnostic; a Runner without it (nil, a test fake, a future
// non-docker target) is simply never swept. isOrphan is called by the substrate
// with each labeled run id; only api can read run rows to answer it.
type SandboxOrphanSweeper interface {
	SweepOrphanedSandboxes(ctx context.Context, minAge time.Duration, isOrphan func(runID uuid.UUID) bool) (int, error)
}

// SandboxOrphanHolder is the sweep with a hold (WARDYN_ORPHAN_SWEEP_HOLD): an orphan held(runID) names has its
// proxy stopped and its agent stopped and kept, never removed. Only the server's own Docker holds; held counts them.
type SandboxOrphanHolder interface {
	SweepOrphanedSandboxesHolding(ctx context.Context, minAge time.Duration, isOrphan, held func(runID uuid.UUID) bool) (swept, heldN int, err error)
}

// ReconcileOnBoot rebuilds the safety net that keeps a run from stranding non-terminal forever with a live sandbox and
// un-revoked credentials, then keeps rebuilding it for the life of the daemon. Three parts, safe under different conditions:
//  1. finalizeUndispatchedRuns, at boot AND on a slow cadence: a non-terminal run older than undispatchedGrace with no sandbox
//     ref cannot still be provisioning anywhere. It is the only reaper of that state and its process may never boot again.
//  2. sweepRunWatchers, at boot AND every watcherSweepInterval: claims runs whose watcher lease has gone stale, so a run orphaned
//     by a pod that never comes back is adopted by ANY live replica, which the per-run watcher goroutine cannot do alone.
//  3. sweepOrphanedBuilds, at boot AND every buildSweepInterval, independent of s.cfg.Runner: reaps envbuild containers left by a
//     crashed process (ImageBuildSweeper). Boot alone is NOT enough: the sweep's age gate (2*BuildTimeout, envbuild/reaper.go)
//     leaves an orphan of a restart-in-seconds too young to reap, and its writable layer would leak until a boot weeks away.
//
// Best-effort: errors are logged, never fatal. Adopted watchers run on the daemon base context so they outlive this call, and
// observe the AGENT via the persisted agent_exec_id, so an idle-container run whose agent exited is finalized, not stranded.
func (s *Server) ReconcileOnBoot(ctx context.Context) error {
	// Coverage first: every live run's masking manifest is loaded here, so a
	// restarted replica masks (and its doors admit) before the first request
	// asks, on any replica, whether or not it ever holds a watcher lease.
	buildErr := errors.Join(s.loadMaskManifests(ctx), s.sweepOrphanedBuilds(ctx))
	if _, ok := s.cfg.ImageBuilder.(ImageBuildSweeper); ok && s.watcherBaseCtx() != nil {
		s.goBackground(func() { s.orphanedBuildSweeper(s.watcherBaseCtx(), buildSweepInterval) })
	}
	s.startReuseImageReclaim() // reuse_image_reclaim.go: a pass now, then every reuseImageReclaimInterval
	if s.watcherBaseCtx() != nil {
		s.goBackground(func() { s.runCPHeartbeat(s.watcherBaseCtx()) })
		s.goBackground(func() { s.runInputSweeper(s.watcherBaseCtx()) }) // run_inputs_internal.go
	} // every replica beats, runner or not (cp_heartbeat.go)
	if s.cfg.Runner == nil {
		return buildErr
	}
	if netpol := s.auditK8sNetpolIfUnenforced(ctx); s.cfg.Runner.Name() == "k8s" {
		s.goBackground(func() { s.watchK8sNetpolVerdict(s.watcherBaseCtx(), watcherSweepInterval, netpol) })
	}
	// Start the periodic sweep FIRST, before anything that can fail: a transient
	// store error in the boot pass must not disable adoption for the process's
	// whole lifetime, which is exactly what returning early ahead of this line
	// did. Both boot passes then run regardless of the other's error.
	s.goBackground(func() { s.runWatcherSweeper(s.watcherBaseCtx(), watcherSweepInterval) })
	s.startRunEndLoops()
	s.startWorkloadStatusSweeper() // custom-resource workloads' statuses, on their own faster cadence
	s.startServicePrewrappedReaper()
	// sweepOrphanedSandboxes runs LAST: finalizeUndispatchedRuns above has flipped every ref-empty abandoned run terminal, so those
	// runs' leaked containers show to the label sweep as "row terminal, containers still alive". It repeats on the same slow
	// cadence in runWatcherSweeper. NOT wired here: SweepTerminalSandboxes. sweepOrphanedSandboxes ALREADY tears down "terminal run,
	// ref still set, sandbox still alive" via the label listing plus the store-state verdict, and
	// TestReconcileOnBoot_SweepsOrphanedTerminalSandbox asserts that teardown happens EXACTLY ONCE; adding the sweep to this Join
	// would make it twice. Its value is an ON-DEMAND retry (POST /api/v1/admin/sandboxes/sweep, which MDM can schedule) for a laptop
	// that suspends for a week and never reboots. The periodic ticker (cmd/wardynd's runTerminalSandboxSweeper) is not wired in
	// the boot pass either; it bounds each tick to one store.RunsKeysetPager.ListRunsKeyset page. Election is NOT free:
	// claimSingleInstance holds its lock only in the DEFAULT configuration (WARDYN_HA skips it; a Postgres failover can release it
	// under a live daemon), so the ticker takes its own per-tick advisory lock (terminalSandboxSweepTickLock, adapters.go) like the
	// lifecycle reaper's reapTickLock, and a control plane that loses skips the tick. sweepLapsedRunTokens runs after
	// sweepRunWatchers: a run whose container a reboot stopped is then marked lost (reboot) before the same downtime marks it lost (outage).
	return errors.Join(buildErr, s.finalizeUndispatchedRuns(ctx), s.sweepRunWatchers(ctx), s.sweepLapsedRunTokens(ctx), s.reconcileOrphanedSandbox(ctx), s.sweepOrphanedSandboxes(ctx), s.purgeTerminalRunProxyConfigs(ctx))
}

// sweepOrphanedSandboxes tears down the per-run containers of runs whose row no
// longer owns them (see SandboxOrphanSweeper): a run row that is terminal,
// missing, or non-terminal-but-ref-empty-past-grace with no live watcher. The
// store-state verdict lives HERE (only api reads run rows); the label listing +
// deterministic-name teardown + age gate live in the substrate. Best-effort:
// a Runner without the optional capability is a no-op.
func (s *Server) sweepOrphanedSandboxes(ctx context.Context) error {
	sweeper, ok := s.cfg.Runner.(SandboxOrphanSweeper)
	if !ok {
		return nil
	}
	// A store with the narrow read is asked about each container's run as the substrate reports it; any
	// other store is listed once up front, as before.
	var preloaded map[uuid.UUID]types.AgentRun
	if _, narrow := s.cfg.Store.(store.RunSweepReader); !narrow {
		var err error
		if preloaded, err = s.runsByID(ctx, nil); err != nil {
			return fmt.Errorf("sweep orphaned sandboxes: list runs: %w", err)
		}
	}
	var lookupErr error
	lookup := func(runID uuid.UUID) (run types.AgentRun, known bool, err error) {
		if preloaded != nil {
			run, known = preloaded[runID]
			return run, known, nil
		}
		byID, err := s.runsByID(ctx, []uuid.UUID{runID})
		run, known = byID[runID]
		return run, known, err
	}
	// A prewrapped image check's pods carry its attempt ID where a run's carry the run ID: a live attempt
	// is never an orphan, and one past its deadline is swept like any unknown run.
	liveChecks, err := s.cfg.Store.LiveImageCheckAttempts(ctx)
	if err != nil {
		return fmt.Errorf("sweep orphaned sandboxes: list live image checks: %w", err)
	}
	leaser, hasLease := s.cfg.Store.(store.RunWatcherLeaser)
	// A wedged substrate must not hold boot or the single-threaded sweeper (reconcileFinalizeTimeout's
	// hazard); what one sweep leaves, the next takes. The run-op lock waits and the cuts the sweep makes run inside
	// this bound, orphanSweepBound. One cut's failure row may then take up to one runTeardownBudget past it:
	// copyBackCut writes the row on a teardownCtx of its own, so the row of a cut the bound ended, or of one that
	// failed just before it, gets that budget (TestOrphanSweep_ASlowFailureRowTakesOneTeardownBudgetPastTheBound
	// pins this allowance). The sum covers the lock waits, the cuts and that one row, not the whole sweep: each
	// lock's release (its connection closes on a budget of its own) and the sweep's own reads (runsByID,
	// LiveImageCheckAttempts, RunWatcherFresh) run on ctx, outside it.
	sctx, cancel := context.WithTimeout(ctx, orphanSweepBound)
	defer cancel()
	sweepEnd, _ := sctx.Deadline()
	rowless := map[uuid.UUID]bool{} // the ids this pass found with no run row: the only ones a hold may keep
	isOrphan := func(runID uuid.UUID) bool {
		if liveChecks[runID] {
			return false
		}
		run, known, err := lookup(runID)
		if err != nil {
			lookupErr = errors.Join(lookupErr, err)
			return false // a run that cannot be read is never torn down
		}
		if !known {
			rowless[runID] = true
			return true // no run row owns these containers — pure leak
		}
		if isTerminalRunState(run.State) {
			return s.terminalSandboxOrphan(sctx, run, sweepEnd)
		}
		if run.SandboxRef != "" {
			return false // live and tracked — its own lifecycle owns teardown
		}
		// Non-terminal with NO sandbox_ref: abandoned mid-dispatch UNLESS a live
		// watcher still owns it (the SetSandboxRef write was merely lost to a
		// transient store error while the run reached RUNNING with a heartbeating
		// watcher — mirrors finalizeUndispatchedRuns' RunWatcherFresh guard). The
		// substrate's minAge gate is the second guard for a young in-flight dispatch.
		if hasLease {
			fresh, ferr := leaser.RunWatcherFresh(ctx, runID, watcherLeaseStaleAfter)
			if ferr != nil {
				lookupErr = errors.Join(lookupErr, ferr)
				return false // a heartbeat that cannot be read keeps the sandbox; a later sweep decides
			}
			if fresh {
				return false
			}
		}
		return true
	}
	hold, now := s.cfg.OrphanSweepHold, s.cfg.Now()
	held := func(runID uuid.UUID) bool {
		if hold <= 0 || !rowless[runID] {
			return false
		}
		first, _ := s.orphanFirstSeen.LoadOrStore(runID, now)
		return now.Sub(first.(time.Time)) < hold
	}
	var swept, heldN int
	if holder, ok := s.cfg.Runner.(SandboxOrphanHolder); ok && hold > 0 {
		swept, heldN, err = holder.SweepOrphanedSandboxesHolding(sctx, undispatchedGrace, isOrphan, held)
	} else {
		swept, err = sweeper.SweepOrphanedSandboxes(sctx, undispatchedGrace, isOrphan)
	}
	if swept > 0 {
		slog.InfoContext(ctx, "wardynd: orphaned sandbox sweep", slog.Int("swept", swept))
	}
	if heldN > 0 {
		slog.InfoContext(ctx, "wardynd: orphaned sandbox sweep held sandboxes with no run row", slog.Int("held", heldN), slog.Duration("hold", hold))
	}
	if err == nil && lookupErr == nil {
		// A sandbox still there after a failed teardown is asked about again and keeps its first-seen time, so it
		// never earns a second hold; a swept or vanished one is not asked about, so its entry goes. A pass that
		// never listed the sandboxes, or never read a row, restarts no count.
		s.orphanFirstSeen.Range(func(k, _ any) bool {
			if !rowless[k.(uuid.UUID)] {
				s.orphanFirstSeen.Delete(k)
			}
			return true
		})
	}
	if err = errors.Join(err, lookupErr); err != nil {
		return fmt.Errorf("sweep orphaned sandboxes: %w", err)
	}
	return nil
}

// terminalSandboxOrphan is the one verdict both label sweeps give a terminal run's sandbox: the cadence sweep
// (sweepOrphanedSandboxes) and the sweep a runner gets when it reconnects (sweepRunnerOrphansOnce). The run ended,
// so its sandbox should already be gone, unless its computer folder's pass back keeps it for the tail owner
// (folderCleanupLoop), or that pass is still running under the end's lock (lockRunEnd). sctx is the sweep's bound
// (orphanSweepBound) and sweepEnd its deadline; the run-op lock it takes is released before it answers.
func (s *Server) terminalSandboxOrphan(sctx context.Context, run types.AgentRun, sweepEnd time.Time) bool {
	if sctx.Err() != nil || !time.Now().Before(sweepEnd) {
		return false // the sweep's bound is spent: no cut, and the run is left to the terminal sweep
	}
	lctx, unlock, free := s.tryLockRunOp(sctx, run.ID)
	if !free {
		return false
	}
	defer unlock()
	// Kept only on a confirmed cut (folderKeepVerdict); a runner that is not here is left, and the tail
	// owner's give-up at the cap ends the keep. The cut runs on the sweep's own bound, not a fresh one per
	// run, so cuts that never answer take one bound in all, and one failure row up to one runTeardownBudget
	// past it (the allowance at sweepOrphanedSandboxes' sctx; the lock's release is outside both). A cut that
	// bound ended decides nothing: the run keeps its ref and is left to the terminal sweep and the next label sweep.
	vctx, vcancel := context.WithDeadline(lctx, sweepEnd)
	defer vcancel()
	v, _, _ := s.folderKeepVerdict(vctx, run, "sandbox.orphan.sweep")
	return v == folderKeepNone && vctx.Err() == nil
}

// reconcileOrphanedSandbox is ReconcileOnBoot's fourth pass: on the finalizeRunTail path a terminal run's SandboxRef survives
// non-empty only when THAT run's own StopSandbox failed. Kill and idle-stop tear down on their own paths and never clear, so their
// runs also reach this sweep (a safe no-op retry); the other three passes skip terminal runs deliberately (isTerminalRunState
// guards below). Nothing else revisits the abandoned container (and its proxy sidecar, which resolved injected credential VALUES
// into memory) after the one failure audit at finalize time, so retry the teardown every boot for every terminal run still carrying
// a ref: StopSandbox is idempotent on an already-gone sandbox (Runner's contract). Clears the ref on success; a failing teardown
// leaves it set (stopSandboxOrAudit audits teardown_error) for the NEXT boot. A runner run's teardown follows the runner's last
// answer: an end it refused is retried as a kill, an end or a kill it applied clears the ref, a kill it refused is not queued again
// unless the runner has since reported that the held kill or end finished after the refusal. With no answer yet it is a kill.
//
// It also re-runs revokeRunCascade: the original teardown may have failed after the revoke ran, or the revoke itself failed, so the
// run may carry an un-revoked identity/broker credential. Retrying is idempotent (denying a denied token is a no-op).
func (s *Server) reconcileOrphanedSandbox(ctx context.Context) error {
	runs, err := s.terminalRunsWithSandbox(ctx)
	if err != nil {
		return fmt.Errorf("reconcile orphaned sandboxes: list runs: %w", err)
	}
	for _, run := range runs {
		heldCall(ctx, heldRevokeBound, func(ctx context.Context) { s.revokeRunCascade(ctx, run.ID) })
		// An end still running its computer folder's pass back holds the run's lock (lockRunEnd).
		if lctx, unlock, free := s.tryLockRunOp(ctx, run.ID); free {
			s.reconcileOrphanedRun(lctx, run, "sandbox.orphan.sweep")
			unlock()
		}
	}
	return nil
}

// reconcileOrphanedRun is reconcileOrphanedSandbox for one terminal run, under the run's lock, audited as action.
func (s *Server) reconcileOrphanedRun(ctx context.Context, run types.AgentRun, action string) {
	if s.boundedKeepVerdict(ctx, run, action) != folderKeepNone {
		// Kept for its computer folder's pass back, which the tail owner (folderCleanupLoop) runs, on a confirmed
		// cut; or a runner that is not here, left until it is, or until the tail owner gives the pass up.
		return
	}
	kind, outcome, answered := s.lastRunnerTeardown(ctx, run)
	torn := false
	switch {
	case answered && outcome == types.RunnerActionSuccess:
		torn = true // the runner applied an end or a kill: a proven stop
	case answered && kind == types.RunnerActionKill && outcome == types.RunnerActionRefused && !s.teardownHoldClearedAfterRefusal(ctx, run):
		return // queued again it would be refused again; the ref stays
	case answered && (kind == types.RunnerActionKill || outcome == types.RunnerActionRefused):
		// A record the runner keeps only for containment refuses an end, every boot, but takes
		// a kill, which stops its agent. A kill the runner refused while it held the run, and
		// has since finished on its own, is queued again, and the runner applies it.
		torn = s.teardownOrAudit(ctx, run.ID, run.SandboxRef, action, boundedTeardown(s.cfg.Runner.KillSandbox))
	case s.cfg.Runner != nil && run.RunnerID != nil && strings.HasPrefix(run.SandboxRef, placement.RunnerRefPrefix(run.RunnerID.String())):
		// A kill, never a stop: a stop is queued for an offline runner (at boot, every runner) as an
		// end, which a runner that cannot keep an ended sandbox refuses and a containment-only record
		// refuses too. Every runner takes a kill, and a terminal run's sandbox has nothing to keep.
		torn = s.teardownOrAudit(ctx, run.ID, run.SandboxRef, action, boundedTeardown(s.cfg.Runner.KillSandbox))
	default:
		torn = s.cfg.Runner == nil || s.teardownOrAudit(ctx, run.ID, run.SandboxRef, action, boundedTeardown(s.cfg.Runner.StopSandbox))
	}
	if !torn {
		return // still stuck; audited above, ref stays set for the next boot
	}
	// A copy back still owed is given up first, while the ref the give-up needs is set: once the ref is cleared no
	// pass runs again, and the record would still show the changes as owed with no given_up row. A record not final
	// yet keeps the ref, and the next boot tries again (the teardown is idempotent).
	var final bool
	var gerr error
	heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { final, gerr = s.giveUpFolderStopped(ctx, run) })
	if !final {
		slog.WarnContext(ctx, "wardynd: orphan sweep tore down a sandbox whose folder copy back could not be given up; its ref stays",
			slog.String("run_id", run.ID.String()), slog.Any("err", gerr))
		return
	}
	var serr error
	heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { serr = s.clearSandboxRef(ctx, run.ID) })
	if serr != nil {
		slog.ErrorContext(ctx, "wardynd: orphan sweep tore down the sandbox but could not clear its ref",
			slog.String("run_id", run.ID.String()), slog.Any("err", serr))
	}
}

// reconcileCutBound is the bound of one boot orphan pass cut; a variable only so a test can shorten it.
var reconcileCutBound = reconcileFinalizeTimeout

// orphanSweepBound is the label sweep's bound (sweepOrphanedSandboxes) on its run-op lock waits and the cuts it
// makes, which all share it; one cut's failure row may take up to one runTeardownBudget past it. It does not bound
// the whole sweep: the locks' release and the sweep's own reads are outside it. A variable only so a test can
// shorten it.
var orphanSweepBound = reconcileFinalizeTimeout

// boundedKeepVerdict is folderKeepVerdict on the bound of one boot teardown call (reconcileFinalizeTimeout): the
// cut it makes is a substrate call, and one that never answers must not hold boot. A cut that timed out is
// unconfirmed, so the verdict is folderKeepNone and the caller stops the sandbox.
func (s *Server) boundedKeepVerdict(ctx context.Context, run types.AgentRun, action string) folderKeep {
	ctx, cancel := context.WithTimeout(ctx, reconcileCutBound)
	defer cancel()
	v, _, _ := s.folderKeepVerdict(ctx, run, action)
	return v
}

// boundedTeardown bounds one teardown call of the boot orphan pass like a finalize
// (reconcileFinalizeTimeout): a substrate that never answers would otherwise hold boot before the
// control plane serves, every restart. A timed-out teardown is audited and keeps its ref for the next boot.
func boundedTeardown(teardown func(context.Context, string) error) func(context.Context, string) error {
	return func(ctx context.Context, ref string) error {
		ctx, cancel := context.WithTimeout(ctx, reconcileFinalizeTimeout)
		defer cancel()
		return teardown(ctx, ref)
	}
}

// lastRunnerTeardown is the runner's latest answer to a queued end or kill of
// run's sandbox, or answered false off Postgres, for a run on no runner, or
// when it cannot be read (the sweep then tears the sandbox down as for no answer:
// a kill for a run on a runner, a stop otherwise).
func (s *Server) lastRunnerTeardown(ctx context.Context, run types.AgentRun) (types.RunnerActionKind, string, bool) {
	st, ok := s.cfg.Store.(store.PG)
	if !ok || run.RunnerID == nil || s.cfg.Runner == nil {
		return "", "", false
	}
	// Read under the run's lock on a bound of its own, so a store that never answers cannot hold the lock,
	// or boot past its bound for each run.
	rctx, cancel := context.WithTimeout(ctx, heldStoreCallBound)
	defer cancel()
	kind, outcome, answered, err := st.LastRunnerTeardown(rctx, run.ID, run.SandboxRef)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: orphan sweep could not read the runner's last teardown answer",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return "", "", false
	}
	return kind, outcome, answered
}

// sweepOrphanedBuilds reaps envbuild build containers orphaned by a crashed or
// restarted process (see ImageBuildSweeper). Independent of s.cfg.Runner — an
// image builder can be configured on its own — and best-effort: an
// ImageBuilder that doesn't implement the optional capability (nil, a test
// fake, or a future non-docker target) is simply not swept.
func (s *Server) sweepOrphanedBuilds(ctx context.Context) error {
	sweeper, ok := s.cfg.ImageBuilder.(ImageBuildSweeper)
	if !ok {
		return nil
	}
	if err := sweeper.SweepOrphanedBuilds(ctx); err != nil {
		return fmt.Errorf("sweep orphaned envbuild containers: %w", err)
	}
	return nil
}

// buildSweepInterval is how often sweepOrphanedBuilds re-runs after the boot
// pass. What counts as orphaned is decided entirely by the sweep's own age gate
// (2*BuildTimeout); this interval only bounds how long a container survives
// AFTER crossing that line. imageBuildTimeout is the proportionate tick — one
// ContainerList per half hour is free next to the writable layer it reclaims,
// and it caps the leak at a build timeout rather than "until the next boot".
const buildSweepInterval = imageBuildTimeout

// orphanedBuildSweeper re-runs the orphaned-build sweep on a cadence for the
// life of the daemon. Started only when an ImageBuildSweeper is actually
// configured (ReconcileOnBoot), and panic-safe: a panic here must not crash the
// control plane, it just returns the sweep to boot-only.
func (s *Server) orphanedBuildSweeper(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// Recover PER TICK: one panicking tick must not degrade
			// the sweep to boot-only for the whole process lifetime.
			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.ErrorContext(ctx, "wardynd: PANIC in orphaned build sweep tick (contained; sweep continues next tick)",
							slog.Any("panic", r))
					}
				}()
				// Recorded as the orphaned_build sweep: an error is an attempt
				// without a success.
				if err := s.cfg.SweepHealth.Tick(ctx, sweephealth.OrphanedBuild, s.sweepOrphanedBuilds); err != nil {
					slog.WarnContext(ctx, "wardynd: orphaned build sweep", slog.Any("err", err))
				}
			}()
		}
	}
}

// undispatchedGrace is how old a run with no sandbox ref must be before the
// reconciler is allowed to call it abandoned. imageBuildTimeout is the deadline
// EVERY image-build lane runs under (runs_create.go BYOI / devcontainer /
// workspace), but it is measured from the start of the build, which is itself
// after the run row + its grants are written, and CreateSandbox (an image pull)
// still has to finish before sandbox_ref lands. So a run's age at that moment
// can exceed imageBuildTimeout even on the happy path, and the honest ceiling is
// the build deadline plus that tail. Doubling it is the deliberately blunt
// margin: being late costs an abandoned run one more grace period of stranding,
// being early FAILS a healthy run mid-dispatch and tears its sandbox down.
const undispatchedGrace = 2 * imageBuildTimeout

// finalizeUndispatchedRuns finalizes every slot-holding run (types.SlotHoldingRunStates) that never got a sandbox ref: the dispatch
// goroutine that would have provisioned it died with the previous process, so nothing will ever start it. FAILED + revoke. A QUEUED
// run is never here: it has no sandbox and waits past the grace by design.
//
// The age gate is what makes this safe to run PERIODICALLY, and it has to be: this is the ONLY reaper of a sandbox-less run (the
// watcher sweep requires a sandbox_ref and the idle reaper only looks at RUNNING runs), so a crash inside a young run's build window
// would strand it PENDING with a live run token and un-revoked grants, the one boot that could reap it having seen it too young.
// The scan is table-wide and under multiple replicas "boot" is not this process's private event: without the gate ANY replica
// restarting would FAIL every in-flight pre-dispatch run fleet-wide. undispatchedGrace is the ceiling on how long a healthy run
// can sit here, so past it only a dead process can explain it.
func (s *Server) finalizeUndispatchedRuns(ctx context.Context) error {
	return s.finalizeUndispatched(ctx, uuid.Nil)
}

// finalizeUndispatchedOnReady is finalizeUndispatchedRuns for the runs bound to runnerID, in the background once its
// session is READY: the inventory that shows what the runner holds has just arrived, and the periodic pass is up to
// undispatchedGrace away.
func (s *Server) finalizeUndispatchedOnReady(runnerID uuid.UUID) {
	s.goBackground(func() {
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(s.cfg.BaseCtx, "wardynd: PANIC in a connected runner's undispatched run reconcile (contained)",
					slog.String("runner_id", runnerID.String()), slog.Any("panic", r))
			}
		}()
		if err := s.finalizeUndispatched(s.cfg.BaseCtx, runnerID); err != nil {
			slog.WarnContext(s.cfg.BaseCtx, "wardynd: undispatched run reconcile for a runner that connected; left for the periodic pass",
				slog.String("runner_id", runnerID.String()), slog.Any("err", err))
		}
	})
}

// finalizeUndispatched is finalizeUndispatchedRuns, for the runs bound to runnerID only when it is not uuid.Nil.
func (s *Server) finalizeUndispatched(ctx context.Context, runnerID uuid.UUID) error {
	runs, err := s.undispatchedRuns(ctx)
	if err != nil {
		return err
	}
	now, err := s.dbNow(ctx) // admitted_at and created_at are database times
	if err != nil {
		return err // nothing is finalized; the next pass reads the clock again
	}
	leaser, hasLease := s.cfg.Store.(store.RunWatcherLeaser)
	var finalized int
	for _, run := range runs {
		if runnerID != uuid.Nil && rowRunner(run) != runnerID {
			continue
		}
		// A promoted run's dispatch window starts when it left the queue, not when it was requested.
		started := run.CreatedAt
		if run.AdmittedAt != nil {
			started = *run.AdmittedAt
		}
		if now.Sub(started) < undispatchedGrace {
			continue // still inside its own dispatch window; not abandoned
		}
		// A FRESH watcher lease means a LIVE process is responsible for this run:
		// a run whose SetSandboxRef write was merely lost to a
		// transient store error reaches RUNNING with SandboxRef=="" but a live
		// completion watcher heartbeating its lease. Finalizing it would false-fail a
		// working agent mid-task and leak its sandbox forever (reconcileFinalize has
		// ref=="" so tears nothing down). Only reap when no live watcher owns it. A store with no lease
		// keeps today's behavior; a lease that cannot be read defers the run to a later pass.
		if hasLease {
			fresh, ferr := leaser.RunWatcherFresh(ctx, run.ID, watcherLeaseStaleAfter)
			if ferr != nil {
				slog.WarnContext(ctx, "wardynd: undispatched run's watcher heartbeat unreadable; left for a later pass",
					slog.String("run_id", run.ID.String()), slog.Any("err", ferr))
				continue
			}
			if fresh {
				continue
			}
		}
		snap := strandedSnapshot{ref: "", execID: run.AgentExecID}
		if hasLease {
			snap.staleAfter = watcherLeaseStaleAfter
		}
		if s.reconcileFinalizeStranded(ctx, run.ID, types.RunFailed, "never dispatched: no sandbox and no live watcher past the dispatch-grace ceiling", snap) {
			finalized++
		}
	}
	if finalized > 0 {
		slog.InfoContext(ctx, "wardynd: boot reconciliation", slog.Int("finalized", finalized))
	}
	return nil
}

// sweepRunWatchers claims the watcher lease on every non-terminal run whose lease
// has gone stale (see store.ClaimStaleRunWatchers — the claim is a conditional
// UPDATE ... RETURNING, so concurrent sweeps on two replicas cannot both adopt
// the same run; a runner's runs go to the replica holding its session, the only
// one that can probe them) and re-derives the state of each run it claimed.
//
// Claimed runs are exactly those with a sandbox and no live watcher: a pod that
// died mid-run, an interactive run (which never had a completion watcher), or a
// run this process itself dispatched before a store error killed its watcher.
func (s *Server) sweepRunWatchers(ctx context.Context) error {
	leaser, ok := s.cfg.Store.(store.RunWatcherLeaser)
	if !ok {
		return nil
	}
	runs, stamp, err := leaser.ClaimStaleRunWatchers(ctx, s.leaseOwner(), watcherLeaseStaleAfter, s.heldRunnerSessions())
	if err != nil {
		return err
	}
	claim := watcherClaim{stamp: stamp, graceEnds: time.Now().Add(cmp.Or(s.strandGrace, strandedDispatchGrace))}
	base := s.watcherBaseCtx()
	var reattached, finalized int
	runs = s.failInterruptedMacPreps(runs, claim) // a macOS VM run whose prep a restart cut short is ended, not adopted
	for _, run := range runs {
		if s.endInterruptedGatedStart(ctx, run, claim) { // a start held for the policy readback (run_gated_strand.go)
			continue
		}
		// Strand guard: a crash between SetSandboxRef and Exec leaves a non-interactive task run with a sandbox_ref but no persisted
		// agent_exec_id. Probing the container with an empty exec id falls back to container Status, which reads the sleep-infinity
		// holder as RUNNING forever, so the run would be babysat eternally (the strand the sweep exists to close). Finalize it
		// instead; an interactive run legitimately has no exec id, so it is exempt.
		//
		// Keyed on a GENUINELY empty AgentExecID only: dispatch (runs_dispatch.go, mainProcessExecID) persists a non-empty sentinel for an
		// exec-less (krun) launch, which is a live, healthy run. Do NOT widen this to "AgentExecID doesn't look like a real exec id": ""
		// must stay reserved for "SetRunAgentExecID was never called".
		//
		// No age gate: dispatch HOLDS the watcher lease from just before SetSandboxRef until the completion watcher takes over
		// (runs_dispatch.go), so a STALE lease means its dispatcher is gone, or could not stamp (a database outage, a suspended host).
		// endLostStart tells them apart. (An age>undispatchedGrace gate left the fast-crash/multi-replica case stranded forever.)
		if !run.Interactive && run.Task != "" && run.AgentExecID == "" {
			s.endLostStart(run.ID, claim, func(ctx context.Context) bool {
				return s.reconcileFinalizeStranded(ctx, run.ID, types.RunFailed,
					"reconciled: dispatched a sandbox but the agent was never exec'd (dispatcher lost mid-dispatch)",
					strandedSnapshot{ref: run.SandboxRef, claimed: claim.stamp})
			})
			continue
		}
		st, serr := s.probeAgent(ctx, run.SandboxRef, run.AgentExecID)
		if serr == nil && s.endGatedSample(run, st, claim) { // a held start first seen on this probe
			continue
		}
		if errors.Is(serr, runner.ErrRunnerOffline) && onRunner(run.SandboxRef) {
			// The session to the run's runner ended after the claim. Attach no watcher: the claim's
			// lease goes stale, and a later sweep, on whichever replica then holds it, adopts it.
			continue
		}
		// A genuinely-gone sandbox/agent reports a terminal STATE (RunStopped), not
		// an error — an error means the probe couldn't determine liveness (a docker
		// daemon blip). Do NOT finalize a possibly-healthy run on a transient error;
		// attach a watcher that retries and only gives up after a bounded error run.
		// Only a definitive terminal STATE finalizes here.
		if serr == nil && isTerminalRunState(st.State) {
			// An interactive run whose container exited under it (a reboot) is
			// kept, not finalized (run_lost.go).
			switch s.probeRunnerSandbox(ctx, run, run.SandboxRef, st) {
			case runnerProbeEnded:
				finalized++
				continue
			case runnerProbeAbsent:
				s.startMCPSandboxWatcher(run.ID)
				s.goBackground(func() { s.reconcileWatch(base, run.ID, run.SandboxRef, run.AgentExecID) })
				reattached++
				continue
			}
			if s.keepRebootedRun(ctx, run, st) {
				continue
			}
			final := types.RunFailed
			if st.ExitCode != nil && *st.ExitCode == 0 {
				final = types.RunCompleted
			}
			if s.reconcileFinalizeExit(ctx, run.ID, final, run.SandboxRef, "reconciled after watcher lease expired", st) {
				finalized++
			}
			continue
		}
		// Still alive (or momentarily unreachable): attach a watcher so the run
		// finalizes when the agent actually exits, not on a transient probe error.
		s.startMCPSandboxWatcher(run.ID)
		s.goBackground(func() { s.reconcileWatch(base, run.ID, run.SandboxRef, run.AgentExecID) })
		reattached++
	}
	if reattached > 0 || finalized > 0 {
		slog.InfoContext(ctx, "wardynd: run watcher sweep",
			slog.Int("reattached", reattached), slog.Int("finalized", finalized))
	}
	return nil
}

// watcherClaim is one sweep's claim of the leases it took.
type watcherClaim struct {
	// stamp is the heartbeat the claim wrote, on the database's clock: a run that still carries it has been stamped by
	// no live process since.
	stamp time.Time
	// graceEnds is when, on this process's clock, a run whose start is unfinished may be ended by that.
	graceEnds time.Time
}

// endLostStart ends, in the background, a claimed run whose start its dispatcher left unfinished, once claim's grace
// has passed: end makes the write, held to claim's stamp, and reports whether it landed. The grace counts from the
// claim, not from this call, so slow probes of the batch's earlier runs do not push an end past the next sweep's
// claim, which would refuse it. A run left as it is, on shutdown or a failed write, is claimed again once the lease
// goes stale.
func (s *Server) endLostStart(runID uuid.UUID, claim watcherClaim, end func(context.Context) bool) {
	ctx := s.watcherBaseCtx()
	s.goBackground(func() {
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "wardynd: PANIC ending a run whose start was interrupted (contained; a later sweep retries)",
					slog.String("run_id", runID.String()), slog.Any("panic", r))
			}
		}()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(claim.graceEnds)):
		}
		if end(ctx) {
			slog.InfoContext(ctx, "wardynd: ended a run whose start was interrupted", slog.String("run_id", runID.String()))
		}
	})
}

// watcherProbeTimeout bounds ONE AgentStatus probe. Both probe sites run on the
// daemon-lifetime context, which never expires, so without a deadline a wedged
// docker socket hangs the sweep (single-threaded: one wedged run stalls every
// other run's adoption) or freezes a watcher that keeps its lease fresh from its
// own goroutine — so no replica ever adopts that run either.
const watcherProbeTimeout = 10 * time.Second

// probeAgent runs one deadline-bounded AGENT liveness probe (the persisted exec
// id, not the container — an idle exec sandbox reports RUNNING forever).
func (s *Server) probeAgent(ctx context.Context, ref, agentExecID string) (runner.Status, error) {
	pctx, cancel := context.WithTimeout(ctx, watcherProbeTimeout)
	defer cancel()
	return s.cfg.Runner.AgentStatus(pctx, ref, agentExecID)
}

// holdRunWatcherLease marks this process as the live watcher for runID and keeps
// the lease fresh until the returned stop is called. Every watcher goroutine
// holds one: the lease is what stops another replica's sweep from adopting a run
// this process is already watching, and its going stale is what lets a replica
// adopt one whose watcher died with its pod.
//
// Nothing is cleared on stop. A watcher that finalized its run leaves it terminal
// (the sweep skips it by state), and a watcher that exits WITHOUT finalizing —
// daemon shutdown — must leave the lease to expire so another replica takes over.
func (s *Server) holdRunWatcherLease(ctx context.Context, runID uuid.UUID) (stop func()) {
	if _, ok := s.cfg.Store.(store.RunWatcherLeaser); !ok {
		return func() {}
	}
	s.stampRunWatcherLease(ctx, runID)
	done := make(chan struct{})
	go func() {
		// The ticker runs on its OWN goroutine, so the watcher's recover() does not
		// cover it: an unrecovered panic in a store driver here would take the whole
		// daemon down. Contain it — the lease then simply expires and another sweep
		// adopts the run, which is the already-safe path.
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "wardynd: PANIC in run watcher heartbeat (contained; lease left to expire)",
					slog.String("run_id", runID.String()), slog.Any("panic", r))
			}
		}()
		tick := time.NewTicker(watcherHeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				s.stampRunWatcherLease(ctx, runID)
			}
		}
	}()
	return func() { close(done) }
}

// stampRunWatcherLease writes ONE "I am responsible for this run" heartbeat —
// the single funnel for every lease WRITE (the held lease's ticker, and
// dispatch's one stamp once the run finally has a sandbox to watch). A store
// without the seam (the ~30 test doubles that embed store.Store) simply does not
// lease, which is why the assert lives here rather than at each call site.
//
// Best-effort: a failed stamp only risks another replica adopting a run this one
// still watches, which is already safe — the terminal transition is a CAS, so
// exactly one of the two watchers wins it.
func (s *Server) stampRunWatcherLease(ctx context.Context, runID uuid.UUID) {
	leaser, ok := s.cfg.Store.(store.RunWatcherLeaser)
	if !ok {
		return
	}
	if err := leaser.HeartbeatRunWatcher(ctx, runID, s.leaseOwner()); err != nil {
		slog.WarnContext(ctx, "wardynd: run watcher heartbeat",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// releaseUncreatedRunLease, deferred by a dispatch, clears runID's lease owner unless *created (the
// dispatch created a sandbox) or a sandbox is recorded for it
// (store.PG.ReleaseUncreatedRunWatcher). Best-effort, like a stamp: a failure leaves the owner
// to age out with its heartbeat, as before.
func (s *Server) releaseUncreatedRunLease(ctx context.Context, runID uuid.UUID, created *bool) {
	if *created {
		return
	}
	rel, ok := s.cfg.Store.(interface {
		ReleaseUncreatedRunWatcher(context.Context, uuid.UUID) error
	})
	if !ok {
		return
	}
	if err := rel.ReleaseUncreatedRunWatcher(ctx, runID); err != nil {
		slog.WarnContext(ctx, "wardynd: releasing an uncreated run's watcher lease failed",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// watcherBaseCtx is the daemon-lifetime context every detached watcher and the
// sweeper run on (never a request ctx, which dies when the handler returns).
// api.New sets BaseCtx unconditionally, so this is never nil.
func (s *Server) watcherBaseCtx() context.Context { return s.cfg.BaseCtx }

// reconcileProbeErrorCeiling bounds how LONG (wall-clock) a reconcile watcher
// tolerates PERSISTENT AgentStatus probe errors before giving up on a
// genuinely-wedged ref: AgentStatus returns an error only for daemon-level
// unreachability (a gone sandbox arrives as a terminal STATE, not an error) or
// an ambiguous exec-404 under a still-running container — and a routine
// loaded-dockerd restart, or a live-restore exec-map loss, errors for a minute
// or two, which would false-fail every in-flight run adopted onto
// reconcileWatch after a wardynd restart under a short, count-based ceiling.
// So the watcher BACKS OFF while errors persist and only
// finalizes after this generous ceiling, and prefers a definitive "gone"
// observation (a successful probe returning a terminal state) to ever finalizing.
const reconcileProbeErrorCeiling = 30 * time.Minute

// reconcileProbeMaxBackoff caps the error backoff interval.
const reconcileProbeMaxBackoff = 60 * time.Second

// reconcileWatchIntervalNS is reconcileWatch's base probe interval, 5s. An
// atomic of nanoseconds (not a const) purely so a test can shrink it instead
// of waiting out the real tick, without racing a detached watcher goroutine
// that reads it while a later test restores it (the sshHandshakeTimeoutNS
// pattern). TestReconcileWatchInterval_ProductionValueUnchanged pins it.
var reconcileWatchIntervalNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(int64(5 * time.Second))
	return &v
}()

// reconcileWatch polls a re-adopted sandbox's agent liveness until it exits, then
// finalizes the run and runs the revoke cascade. Panic-safe (a panic here must
// not crash the control plane).
func (s *Server) reconcileWatch(ctx context.Context, runID uuid.UUID, ref, agentExecID string) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "wardynd: PANIC in reconcile watcher (contained)",
				slog.String("run_id", runID.String()), slog.Any("panic", r))
		}
	}()
	// This goroutine is now the run's watcher, so it owns the lease: hold it for
	// as long as it watches, and let it expire when it stops (so the next sweep,
	// here or on another replica, adopts the run).
	stopLease := s.holdRunWatcherLease(ctx, runID)
	defer stopLease()
	// A run adopted live by a process with no tail for it resumes its output
	// capture from the substrate, so the run's end persists all of it.
	s.resumeRunOutput(ctx, runID, ref)
	baseInterval := time.Duration(reconcileWatchIntervalNS.Load())
	tick := time.NewTicker(baseInterval)
	defer tick.Stop()
	backoff := baseInterval
	var firstErr time.Time // when the current run of consecutive errors began
	gateChecked := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			st, err := s.probeAgent(ctx, ref, agentExecID)
			if err != nil {
				// A probe error is NOT "the run finished" (a gone sandbox arrives as a
				// terminal STATE, not an error) — finalizing here would false-kill a
				// healthy RUNNING run on a daemon blip or a >60s loaded-dockerd restart.
				// BACK OFF and keep the sandbox alive; only give up
				// after a generous wall-clock ceiling for a genuinely-wedged ref.
				if errors.Is(err, runner.ErrRunnerOffline) && onRunner(ref) {
					// No live session to the run's runner here (another replica may hold it): stop, and
					// leave the lease to expire, so a later sweep, maybe on that replica, adopts the run.
					// A runner run is never finalized here (reconcileFinalize), so nothing is lost.
					return
				}
				if firstErr.IsZero() {
					firstErr = s.cfg.Now()
				}
				if s.cfg.Now().Sub(firstErr) >= reconcileProbeErrorCeiling {
					s.reconcileFinalize(ctx, runID, types.RunFailed, ref, "reconciled: sandbox persistently unreachable")
					return
				}
				backoff = min(backoff*2, reconcileProbeMaxBackoff)
				tick.Reset(backoff)
				continue
			}
			if !firstErr.IsZero() { // recovered — reset the run + interval
				firstErr = time.Time{}
				backoff = baseInterval
				tick.Reset(baseInterval)
			}
			switch s.watchGatedStart(ctx, runID, ref, agentExecID, st, &gateChecked) {
			case gatedWatchStop:
				return
			case gatedWatchRetry:
				continue // a held start still undecided: no other handling of st until it is
			}
			if isTerminalRunState(st.State) {
				run, gerr := s.cfg.Store.GetRun(ctx, runID)
				if gerr != nil {
					// One failed read must not skip the keep-after-reboot path and finalize: the next tick reads again.
					slog.WarnContext(ctx, "reconcile watch: read run before finalizing", slog.String("run_id", runID.String()), slog.Any("err", gerr))
					continue
				}
				switch s.probeRunnerSandbox(ctx, run, ref, st) {
				case runnerProbeEnded:
					return
				case runnerProbeAbsent:
					continue // not yet confirmed: the next tick checks again, due within store.RunnerSandboxGoneAfter
				}
				if s.keepRebootedRun(ctx, run, st) {
					return
				}
				final := types.RunFailed
				if st.ExitCode != nil && *st.ExitCode == 0 {
					final = types.RunCompleted
				}
				s.reconcileFinalizeExit(ctx, runID, final, ref, "reconciled exit", st)
				return
			}
		}
	}
}

// runnerNeverGivenTask reports whether the connected runner that holds run's sandbox answers, now, that it was never
// given the run's task. Every doubt answers false, and the runner keeps the run: an interactive run or one with no task,
// an execution that is bound, missing or another runner's, and a runner that is offline, does not answer in time, or is
// too old to say.
//
// The answer stays true until the end lands only for an end held to a sweep's claim: every Exec stamps the run's
// heartbeat before it is sent (dispatchedGeneration), so one sent since the claim refuses the end, and one asked for
// after the end is refused.
func (s *Server) runnerNeverGivenTask(ctx context.Context, run types.AgentRun) bool {
	prover, ok := s.cfg.Runner.(runner.ExecutionProver)
	st, serr := s.runnerExecutionStore()
	if !ok || serr != nil || run.Interactive || run.Task == "" || run.AgentExecID != "" {
		return false
	}
	ex, err := st.RunnerExecutionOf(ctx, run.ID)
	if err != nil || ex.RunnerID != rowRunner(run) || ex.Operation != runnerwire.MethodExec || ex.ExecID != "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, watcherProbeTimeout)
	defer cancel()
	attempted, err := prover.ExecutionAttempted(ctx, run.SandboxRef, ex.Generation)
	return err == nil && !attempted
}

// runnerReceived reports whether the run's runner may have been handed its task: the run has a runner execution row,
// and nothing shows that row was never acted on (store.PG.RunnerExecutionUnsent). A run with no task has no row, even
// while the runner holds its sandbox. A store that cannot say, or a read that fails, answers yes, so the receipt
// worker keeps the run.
//
// A runner reports what it holds once per session, so one that reconnected before the run's dispatcher was silent long
// enough never says more. Its session is then ended, on whichever replica holds it, and the fresh one's inventory, which
// began late enough to decide, is read once that is READY (finalizeUndispatchedOnReady): one reconnect, not one per pass.
// Only the session whose inventory was read is ended, so passes that read it side by side, and the runs of one pass,
// never end the fresh one.
func (s *Server) runnerReceived(ctx context.Context, runID, runnerID uuid.UUID) bool {
	ex, ok := s.cfg.Store.(interface {
		RunnerExecutionOf(context.Context, uuid.UUID) (store.RunnerExecution, error)
		RunnerExecutionUnsent(context.Context, uuid.UUID, time.Duration) (unsent bool, ask uuid.UUID, err error)
	})
	if !ok {
		return true
	}
	if _, err := ex.RunnerExecutionOf(ctx, runID); err != nil {
		return !errors.Is(err, store.ErrNotFound)
	}
	unsent, ask, err := ex.RunnerExecutionUnsent(ctx, runID, watcherLeaseStaleAfter)
	if st, ok := s.cfg.Store.(store.RunnerStore); ok && ask != uuid.Nil {
		if err := s.runnerHub(st).GoawaySession(ctx, runnerID, ask.String()); err != nil {
			slog.WarnContext(ctx, "wardynd: a run whose start was interrupted waits for its runner's next session",
				slog.String("run_id", runID.String()), slog.Any("err", err))
		}
		s.publishNotice(livebus.KindRunnerGoaway, runnerID, runnerGoawayNotice{At: s.cfg.Now(), Session: ask.String()})
	}
	return err != nil || !unsent
}
