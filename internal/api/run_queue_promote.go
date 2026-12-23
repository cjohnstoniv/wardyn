// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Promotion: the oldest waiting run of a pool that can be placed moves from QUEUED to PENDING when the
// pool has a free slot, once, under the pool row's lock (store.PromoteRunQueue). The promoting process
// then starts it (run_queue_start.go). Anyone may promote: a create after its commit, any replica after
// a commit that frees a slot, and the leader's sweep every ten seconds. Correctness rests on the pool
// lock and the state CAS, never on who asks.

// promoteQueue runs one bounded promotion pass for a pool and starts what it promoted, detached. On the
// bound the transaction rolls back and the runs stay QUEUED for the next pass. ctx is the caller's, for
// the log lines only. The error is what the pass could not do (a failed read or write, or the bound); a
// pool at capacity, or a run that cannot be placed yet, is a wait and not an error.
func (s *Server) promoteQueue(ctx context.Context, poolID uuid.UUID, bound time.Duration) error {
	qs, ok := s.queueStore()
	if !ok {
		return nil
	}
	// The pass judges other people's runs, so it works on the daemon's own context: a caller's identity
	// on ctx must never reach it. Its judging reads the runners once for each hold key (queueJudging).
	pctx, cancel := context.WithTimeout(withQueueJudging(inheritQueuePass(context.WithoutCancel(s.cfg.BaseCtx), ctx)), bound)
	defer cancel()
	promoted, held, err := qs.PromoteRunQueue(pctx, store.PromotePass{
		PoolID: poolID, DeploymentCap: s.cfg.MaxConcurrentRuns, ScanLimit: queueScanLimit, WatcherOwner: watcherOwner,
		AtCapacityDetail: statusDetailQueuePrefix + string(runnerpool.WaitAtCapacity), HoldKey: queueHoldKey,
	}, s.queueAdmit)
	var errs []error
	switch {
	case err != nil && len(promoted) == 0:
		// The waits it did judge are still recorded below.
		slog.WarnContext(ctx, "wardynd: queue promotion deferred", slog.String("pool_id", poolID.String()), slog.Any("err", err))
		errs = append(errs, fmt.Errorf("promote the queue of pool %s: %w", poolID, err))
	case err != nil:
		slog.WarnContext(ctx, "wardynd: queue promotion judged part of the queue", slog.String("pool_id", poolID.String()),
			slog.Int("promoted", len(promoted)), slog.Any("err", err))
		errs = append(errs, fmt.Errorf("promote the queue of pool %s: %w", poolID, err))
	}
	// The promoted runs are committed with a lease that only their start renews, so they start before
	// the waits below are recorded: that write is advisory, and one held up behind a lock must not keep a
	// promoted run from its start until the sweep fails it as lost.
	for _, p := range promoted {
		s.runEvents.moved(p.Run.ID, types.RunQueued, types.RunPending)
		s.goBackground(func() { s.startQueuedRun(context.WithoutCancel(s.cfg.BaseCtx), p) })
	}
	// Reason precedence for a waiting run: the pool's cap (runner_pool_at_capacity) outranks a reason
	// found while judging, because the judging held no lock and the pool may have filled since. The store
	// drops these writes when the pool is full by the time it writes them. The write is held to the pass's
	// bound (pctx), so a stuck one gives up and the next pass writes the waits again.
	details := map[uuid.UUID]string{}
	for _, h := range held {
		if h.Wait != "" {
			details[h.RunID] = statusDetailQueuePrefix + h.Wait
		}
	}
	if len(details) > 0 {
		if err := qs.SetHeldQueueWaits(pctx, poolID, details); err != nil {
			slog.WarnContext(ctx, "wardynd: record queue waits", slog.String("pool_id", poolID.String()), slog.Any("err", err))
			errs = append(errs, fmt.Errorf("record queue waits of pool %s: %w", poolID, err))
		}
	}
	return errors.Join(errs...)
}

// queueHoldKey is the runs one owner-wide wait holds (store.PromotePass.HoldKey): the owner under one
// identity and one frozen unit, which see the same pools and runners. The identity is the stored
// authority without its session epoch, revocation sequence, delegated token id and agent, which differ
// between one person's sessions and tokens. queueAuthority.context puts the epoch and the sequence on no
// context: only the start's owner check (queueOwnerLive) reads them. It puts the token id and agent back
// only as the delegation mark (audit.WithDelegation), and the reads of pools and runners ask that mark
// only whether a token was used (neverOperator). A pool or runner read that comes to use the token id or
// agent must be added to this key first.
// A launch that cannot be read is held by no other run: queueAdmit admits it for its start to end.
func queueHoldKey(e store.RunQueueEntry) string {
	var launch queuedLaunch
	if json.Unmarshal(e.Launch, &launch) != nil {
		return e.RunID.String()
	}
	unit := "-"
	if launch.UnitID != nil {
		unit = launch.UnitID.String()
	}
	return e.Owner + "\x00" + queueIdentity(e.Authority) + "\x00" + unit
}

// queueIdentity is a stored authority without the fields that tell one person's sessions and tokens
// apart (queueHoldKey says which and why no pass reads them); bytes that do not parse are their own.
// One row does carry the token id and agent: the audit row of a refusal a kept read writes (a user type
// that is gone, callerSubjects) is stamped with those of the identity's first run of the pass or judging.
func queueIdentity(authority []byte) string {
	var auth queueAuthority
	if json.Unmarshal(authority, &auth) != nil {
		return string(authority)
	}
	auth.Epoch, auth.Seq, auth.Actor = nil, 0, nil
	if auth.Grant != nil {
		auth.Grant = &queueGrant{Portal: auth.Grant.Portal}
	}
	b, _ := json.Marshal(auth) //nolint:errcheck // plain fields only, so it cannot fail
	return string(b)
}

// queueAdmit is the verdict on one waiting run, asked before the pass takes any lock: the run must be
// placeable on a runner of its owner now, and the host and the quota must have room for it. A run that is
// not keeps its place; a host with no room stops the pass. Whether the owner may still launch at all is
// not asked here: the start re-checks that and ends the run with a reason, rather than letting it wait
// for ever behind a refusal. An error is a read that failed, and the run keeps its place.
func (s *Server) queueAdmit(ctx context.Context, pool types.RunnerPool, e store.RunQueueEntry) (store.QueueVerdict, error) {
	var launch queuedLaunch
	if err := json.Unmarshal(e.Launch, &launch); err != nil {
		// Nothing to judge it by: let the start end it with a reason.
		return store.QueueVerdict{Admit: true}, nil
	}
	var auth queueAuthority
	_ = json.Unmarshal(e.Authority, &auth) //nolint:errcheck // an unreadable authority fails the start's own checks
	octx := withQueueRunners(withQueueOwner(auth.context(ctx), e.Owner, e.Authority), e)
	// A run whose drives are kept on a runner the pool no longer lists has no runner here to wait for: it skips
	// only the runner check, is held to the owner, host and quota checks below as any run is, and is admitted
	// with no runner, so the start ends it with the create's own refusal before anything is minted.
	gone, err := s.keptRunnerWithdrawn(octx, pool.ID, launch)
	if err != nil {
		return store.QueueVerdict{}, err
	}
	var room queueRoom
	if !gone {
		if room, err = s.queueRunnerFree(octx, pool, launch); err != nil {
			return store.QueueVerdict{}, err
		}
		if room.wait != "" {
			return store.QueueVerdict{Wait: string(room.wait), Owner: room.ownerWide}, nil
		}
	}
	if wait := s.queueOwnerSignIn(octx, e, launch); wait != "" {
		return store.QueueVerdict{Wait: string(wait)}, nil
	}
	if s.admitHostCapacity(ctx, e.Owner, "runs", false) != nil {
		return store.QueueVerdict{Stop: true}, nil
	}
	// The launch keeps no model-provider choice, so an Azure-gated run is asked about with the default
	// proxy envelope here; its create was asked with the Azure one, and the quota's admission decides.
	// A run a registered runner may take is not asked (queueRoom.fitJudged).
	if room.fitJudged() {
		refused, err := s.queueFitRefuses(ctx, e.RunID, launch)
		if err != nil {
			return store.QueueVerdict{}, err
		}
		if refused {
			return store.QueueVerdict{}, nil
		}
	}
	return store.QueueVerdict{Admit: true, Runners: room.runners, Remotes: room.remotes, Needs: room.needs}, nil
}

// queueFitRefuses reports whether the quota cannot hold the waiting run, its proxied extras counted. A failed read
// of the extras is an error, so the run keeps its place: it is never judged as a run with none.
func (s *Server) queueFitRefuses(ctx context.Context, runID uuid.UUID, launch queuedLaunch) (bool, error) {
	var req createRunRequest
	var extras []runner.ExtraContainer
	// Only a run that asked for extras has any to read.
	if json.Unmarshal(launch.Request, &req) != nil || len(req.Containers) > 0 {
		var err error
		if extras, err = s.dispatchContainers(ctx, runID); err != nil {
			return false, fmt.Errorf("read the run's extra containers for the quota fit: %w", err)
		}
	}
	return s.runFit(ctx, types.RunPolicySpec{Resources: launch.Resources}, time.Duration(launch.LifetimeCapSec)*time.Second, false, false, extras).refusal != "", nil
}

// keptRunnerWithdrawn reports whether the launch's drives are kept on an organisation runner that pool, by its
// member rows read now, no longer lists; within a judging the runner and the member rows are read once
// (queueKeptRunner, queuePoolMembers). It is decided by rows alone, never by an empty candidate list, a kind
// filter or the runner switch: a runner that is still a member (offline, full, in another namespace, or with
// runners switched off or unreadable) is false, and the run is judged as any other. A launch with no such drive, a
// runner that is gone or is not the organisation's, or a store that keeps no runners is false too. A read that
// failed is an error, and the run keeps its place.
func (s *Server) keptRunnerWithdrawn(ctx context.Context, poolID uuid.UUID, launch queuedLaunch) (bool, error) {
	if !launch.Drives || launch.DriveRunner == nil || launch.MountRunner != nil {
		return false, nil
	}
	rs, okRunners := s.cfg.Store.(store.RunnerStore)
	ps, okPools := s.cfg.Store.(store.RunnerPoolStore)
	if !okRunners || !okPools {
		return false, nil
	}
	rn, err := queueKeptRunner(ctx, rs, *launch.DriveRunner)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read the drive's runner: %w", err)
	}
	if rn.OwnerKind != types.RunnerOwnerOrg {
		return false, nil
	}
	members, err := queuePoolMembers(ctx, ps, poolID)
	if err != nil {
		return false, fmt.Errorf("list the pool's members: %w", err)
	}
	return !poolHasRunner(members, rn.ID), nil
}

// queueRoom is queueRunnerFree's answer: why the run cannot start now ("" when it can), whether it names
// its runner, and the runners it may be bound to, each online with room as last read: the owner's own
// runners, and the pool's remote-hosted runners.
type queueRoom struct {
	wait    runnerpool.WaitReason
	pinned  bool
	runners []uuid.UUID
	remotes []string
	// needs is the size the run would start with on each of those runners, by runner key; empty for a
	// launch queued before its unbound size was recorded.
	needs map[string]types.RunnerAmounts
	// pool, candidates and fits are what the wait sentence names a limit from (waitLimitSentence): the
	// pool's name, the online runners the run could go to, and the figures they were judged by. Candidates
	// all lack room when wait is WaitRunnersAtCapacity.
	pool       string
	candidates []poolTarget
	fits       map[string]runnerFit
	// ownerWide says the wait holds every other run of the owner too, whatever it asks for: the pool needs
	// a recording store there is none of, or no runner the owner may use there is online with room for a
	// run of no size. A run that names its runner, or waits for its own barrier, kind, drives, folders or
	// size while a runner has room for another run, holds only itself.
	ownerWide bool
}

// fitJudged reports whether the quota fit judges the run's start: no registered runner can take it, so it
// starts on one of this control plane's own executors, or, with no candidate at all, its start ends it. A
// run a registered runner may take could start there, which this quota does not hold, so its fit is unknown.
func (r queueRoom) fitJudged() bool { return len(r.runners) == 0 }

// contextChoice is the launch's choice of context, as its start binds it (queuedStart.bind).
func (l queuedLaunch) contextChoice() contextChoice {
	return contextChoice{RunIn: l.RunIn, OwningUnits: l.OwningUnits, StrictPins: l.StrictPins}
}

// queueRunnerFree reports whether one of the owner's candidate targets in the pool can take a run now.
// The candidates are the ones the start's fold would keep, by the fold's own filters, each then held to
// room for the size the run would start with there. A pool the owner can no longer see, or a refusal of
// the owner's own (a user type that is gone), counts as free, so the start ends the run with its reason
// instead of leaving it to wait. Only a read that failed is an error. pinned says the launch names its
// runner (runner_id): only that runner is asked.
func (s *Server) queueRunnerFree(ctx context.Context, pool types.RunnerPool, launch queuedLaunch) (queueRoom, error) {
	ps, ok := s.cfg.Store.(store.RunnerPoolStore)
	if !ok {
		return queueRoom{}, nil
	}
	var req createRunRequest
	_ = json.Unmarshal(launch.Request, &req) //nolint:errcheck // an unreadable request pins no runner
	out := queueRoom{pinned: req.RunnerID != ""}
	// The run's frozen unit decides a unit row, as it does at the start (queuedStart.bind).
	rows, refusal := s.queuePermittedPools(withFrozenPoolUnit(ctx, launch.UnitID), ps)
	if refusal != nil {
		if refusal.err != nil && !errors.Is(refusal.err, errUserTypeUnknown) {
			return out, fmt.Errorf("read the owner's pools: %w", refusal.err)
		}
		return out, nil
	}
	row, found := catalogueRow(rows, pool.ID)
	if !found {
		return out, nil
	}
	// The candidates are the start's own: the same targets, the same kinds (kindTargets: the kind asked
	// for, none the profile denies, no runner of the person's for a run with drives) and the same demand
	// on each (placementDemand.refusal: online, the barrier the run was queued at, limits declared, recording
	// under a required setting). A ceiling that cannot be read denies nothing here: the start judges the
	// run against it again.
	in := placementInput{req: &req, reqCC: launch.Barrier, reqCCOK: launch.Barrier != "", drives: launch.Drives, driveRunner: launch.DriveRunner, noLocal: launch.NoLocal,
		mountRunner: launch.MountRunner}
	if ceiling, err := s.queueCeiling(ctx, launch.contextChoice()); err == nil {
		in.ceiling = ceiling
	}
	org, err := queueOrgDefaults(ctx, ps)
	if err != nil {
		return out, fmt.Errorf("read the organisation's runner pool defaults: %w", err)
	}
	requireRecording := org.Recording == types.RecordingRequired || row.Pool.Recording == types.RecordingRequired
	// A required setting with no store has no room anywhere, and no runner coming online changes that, so
	// it is said before any runner is looked at: the start would refuse recording_store_off.
	if requireRecording && s.cfg.RecordingStore == nil {
		out.wait, out.ownerWide = runnerpool.WaitRecordingStoreOff, !out.pinned
		return out, nil
	}
	targets, refusal := s.queuePoolTargets(ctx, &req, ps, row)
	if refusal != nil && refusal.err != nil {
		// A read that failed says nothing about the runners: the run keeps its place with no wait recorded.
		return out, fmt.Errorf("read the pool's runners: %w", refusal.err)
	}
	if refusal != nil {
		out.wait = runnerpool.WaitNoRunnerFree
		return out, nil
	}
	kinds, refusal := s.kindTargets(ctx, in, row.Pool, targets)
	if refusal != nil {
		out.wait = runnerpool.WaitNoRunnerFree
		return out, nil
	}
	// Room is read here without a lock, by each runner's declared limits and In use, for the size the
	// run would start with on that runner; the promotion holds that size to it again under the runner
	// rows' locks, the person's own runners first.
	fits, err := s.queueRunnerFits(ctx)
	if err != nil {
		return out, err
	}
	recordingOnly, err := s.queueRecordingOnly(ctx, req, launch, in.ceiling)
	if err != nil {
		return out, err
	}
	demand := placementDemand{reqCC: in.reqCC, reqCCOK: in.reqCCOK, orgBarrier: org.Barrier, fits: fits, inputs: len(req.Inputs) > 0,
		requireRecording: runnerRecordingDemand(requireRecording, types.MachineKind(req.MachineKind)), recordingOnly: recordingOnly,
		vm: vmBoundaryCounts(req.MachineKind, in.ceiling, s.cfg.IgnoreVMBoundary)}
	out.needs = map[string]types.RunnerAmounts{}
	out.pool, out.fits = row.Pool.Name, fits
	online := out.addCandidates(slices.Concat(kinds[types.PlacementLocal], kinds[types.PlacementRemote]), demand, req.RunnerID, launch.Unbound)
	switch {
	case !online:
		out.wait = runnerpool.WaitNoRunnerFree
	case len(out.runners)+len(out.remotes) == 0:
		out.wait = runnerpool.WaitRunnersAtCapacity
	}
	// Every filter above (kind, barrier, drives, folders, size) only narrows targets, and a run of no size
	// fits wherever any run fits: when no target has room for one, no run that sees these targets (the
	// same queueHoldKey) can start here.
	out.ownerWide = out.wait != "" && !out.pinned && !roomForARun(targets, fits)
	return out, nil
}

// addCandidates adds to r each of targets that meets demand and, for a pinned run, is the runner it names,
// and then each of those with room for the size the run would start with there (startSizeOn of unbound) as
// a runner or remote-hosted runner the run may be bound to. It reports whether any target met demand: an
// online runner the run could go to.
func (r *queueRoom) addCandidates(targets []poolTarget, demand placementDemand, runnerID string, unbound *types.RunnerAmounts) bool {
	online := false
	for _, t := range targets {
		if demand.refusal(t) != "" || (r.pinned && t.id != runnerID) {
			continue
		}
		online = true
		r.candidates = append(r.candidates, t)
		f := demand.fits[t.id]
		var need types.RunnerAmounts
		if unbound != nil && f.limits != nil {
			need = startSizeOn(*unbound, f.limits)
		}
		if t.full || runnerpool.Fits(f.limits, f.used, need) != runnerpool.FitOK {
			continue
		}
		if unbound != nil {
			r.needs[t.id] = need
		}
		if t.runnerID == nil {
			r.remotes = append(r.remotes, t.executor)
		} else {
			r.runners = append(r.runners, *t.runnerID)
		}
	}
	return online
}

// roomForARun reports whether one of targets is online, serves its namespace and has room for a run of
// no size, by the runner limits fits read.
func roomForARun(targets []poolTarget, fits map[string]runnerFit) bool {
	return slices.ContainsFunc(targets, func(t poolTarget) bool {
		f := fits[t.id]
		return !t.offline && t.servesRunsNamespace() && !t.full && runnerpool.Fits(f.limits, f.used, types.RunnerAmounts{}) == runnerpool.FitOK
	})
}

// kickQueue asks every pool with waiting runs to promote, off the caller's path. Concurrent kicks
// coalesce: a kick that finds one running leaves a note for it to go round once more.
func (s *Server) kickQueue() {
	if _, ok := s.queueStore(); !ok {
		return
	}
	if !s.queue.kick.start() {
		return
	}
	s.goBackground(func() {
		for {
			_ = s.promoteWaitingPools(s.cfg.BaseCtx) // logged there; the leader sweep reports it to sweep health
			if !s.queue.kick.again() {
				return
			}
		}
	})
}

// promoteWaitingPools runs one promotion pass for every pool that has waiting runs.
func (s *Server) promoteWaitingPools(ctx context.Context) error {
	qs, ok := s.queueStore()
	if !ok {
		return nil
	}
	ctx = withQueuePass(ctx)
	pools, err := qs.QueuePoolIDs(ctx)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: list pools with waiting runs", slog.Any("err", err))
		return fmt.Errorf("list pools with waiting runs: %w", err)
	}
	var errs []error
	for _, id := range pools {
		if ctx.Err() != nil {
			break
		}
		errs = append(errs, s.promoteQueue(ctx, id, queueSweepBound))
	}
	return errors.Join(errs...)
}

// SweepRunQueue is one tick of the leader's queue sweep: end the booked runs whose time came while scheduled
// runs are off, before their deadline is judged, then the waiting runs whose deadline passed and the ones whose named runner is revoked, fail the promoted runs whose start died, and promote for every
// pool that has waiting runs (a slot may have freed with no commit this replica saw). Every write is a
// CAS under the pool lock, so a second leader for a moment is harmless. A list read or a per-run write
// that fails is returned (joined), so the sweeper's health shows it; the other rows are still done.
func (s *Server) SweepRunQueue(ctx context.Context) error {
	if _, ok := s.queueStore(); !ok {
		return nil
	}
	return errors.Join(
		s.endBookedWhileOff(ctx),
		s.expireQueued(ctx),
		s.endQueuedRunsOfRevokedRunners(ctx),
		s.failStalePromoted(ctx),
		s.promoteWaitingPools(ctx),
	)
}

// endBookedWhileOff ends each waiting run whose booked time has come while scheduled runs are off: FAILED
// scheduled_runs_off, as its start would end it (runQueuedStart), whether or not its pool has a free slot.
func (s *Server) endBookedWhileOff(ctx context.Context) error {
	if envEnabled(envScheduledRuns) {
		return nil
	}
	qs, _ := s.queueStore()
	now := s.cfg.Now().UTC()
	due, err := qs.DueScheduledQueueEntries(ctx, now, 200)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: list due scheduled runs", slog.Any("err", err))
		return fmt.Errorf("list due scheduled runs: %w", err)
	}
	var errs []error
	for _, e := range due {
		errs = append(errs, s.endBookedEntry(ctx, e, now))
	}
	return errors.Join(errs...)
}

// endBookedEntry ends one booked run whose time came while scheduled runs are off.
func (s *Server) endBookedEntry(ctx context.Context, e store.RunQueueEntry, now time.Time) error {
	reason := types.RunEndScheduledRunsOff
	applied, err := s.exitQueued(ctx, e.RunID, types.RunFailed, statusDetailQueuePrefix+string(reason), reason.Sentence())
	if err != nil || !applied {
		return err
	}
	s.metrics.queueWait(queueOutcomeRefused, now.Sub(e.QueuedAt))
	s.recordAudit(ctx, s.auditEvent(&e.RunID, types.ActorSystem, "wardynd", "run.queue.start", e.RunID.String(), "failure",
		mustJSON(map[string]any{"reason": reason, "pool_id": e.PoolID})))
	return nil
}

// expireQueued ends each waiting run past its deadline: FAILED queue_timeout, or queue_sign_in_timeout
// for a scheduled run last held for its owner's sign-in, with run.queue.expire. A booked run whose time came while
// scheduled runs are off ends as endBookedWhileOff ends it, which reads one page a tick and may not have reached it.
//
// The deadline is judged on this server's clock because a server's clock stamped it: entry sets queued_at
// to the run's create time and deadline_at from queued_at and the wait, and queued_at is also the issue
// time of the authority the run waits with, which queueOwnerLive judges as a time on a server's clock.
// Neither is a database stamp, so the database's clock would only add its own skew. A run queued on one
// server and swept on another is judged by the skew between those two servers' clocks.
func (s *Server) expireQueued(ctx context.Context) error {
	qs, _ := s.queueStore()
	now := s.cfg.Now().UTC()
	expired, err := qs.ExpiredQueueEntries(ctx, now, 200)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: list expired queue entries", slog.Any("err", err))
		return fmt.Errorf("list expired queue entries: %w", err)
	}
	var errs []error
	for _, e := range expired {
		if e.StartAt != nil && !e.StartAt.After(now) && !envEnabled(envScheduledRuns) {
			errs = append(errs, s.endBookedEntry(ctx, e, now))
			continue
		}
		reason := s.queueExpiryReason(ctx, e)
		applied, err := s.exitQueued(ctx, e.RunID, types.RunFailed, statusDetailQueuePrefix+string(reason), reason.Sentence())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !applied {
			continue
		}
		waited := now.Sub(e.QueuedAt)
		s.metrics.queueWait(queueOutcomeTimeout, waited)
		s.recordAudit(ctx, s.auditEvent(&e.RunID, types.ActorSystem, "wardynd", "run.queue.expire", e.RunID.String(), "success",
			mustJSON(map[string]any{"waited_sec": int(waited.Seconds()), "deadline_at": e.DeadlineAt, "pool_id": e.PoolID, "reason": reason})))
	}
	return errors.Join(errs...)
}

// queueExpiryReason is why a waiting run past its deadline ends: a scheduled run whose last wait was
// its owner's sign-in says so, every other run waited too long for a slot.
func (s *Server) queueExpiryReason(ctx context.Context, e store.RunQueueEntry) types.RunEndReason {
	if e.StartAt != nil {
		if run, err := s.cfg.Store.GetRun(ctx, e.RunID); err == nil && run.StatusDetail == statusDetailQueuePrefix+string(runnerpool.WaitOwnerSignIn) {
			return types.RunEndQueueSignInTimeout
		}
	}
	return types.RunEndQueueTimeout
}

// queueLeaseStale is how long a promoted run's start may go without touching its lease before the
// process that promoted it is presumed dead: three missed heartbeats, the watcher lease's own window.
const queueLeaseStale = watcherLeaseStaleAfter

// failStalePromoted fails each promoted run (PENDING, no sandbox, admitted_at set) whose start stopped
// touching its lease, revoking any identity it was given, so its slot frees within a tick. A plain
// PENDING run in its image build is never listed: only promotion writes admitted_at. The list is a
// snapshot: failStaleStart's own transition decides, and only a run it ended is audited.
func (s *Server) failStalePromoted(ctx context.Context) error {
	qs, _ := s.queueStore()
	runs, err := qs.StalePromotedRuns(ctx, queueLeaseStale)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: list stale promoted runs", slog.Any("err", err))
		return fmt.Errorf("list stale promoted runs: %w", err)
	}
	var errs []error
	for _, run := range runs {
		won, ferr := s.failStaleStart(ctx, qs, run.ID)
		if ferr != nil {
			errs = append(errs, fmt.Errorf("fail the stale promoted run %s: %w", run.ID, ferr))
			continue
		}
		if !won {
			// A concurrent kill or start moved the run, or its start touched its lease after the list:
			// not this pass's to end, and no failure.
			continue
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.queue.start", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": "start_lost", "pool_id": run.RunnerPoolID})))
	}
	return errors.Join(errs...)
}

// failStaleStart is failAndRevoke for a run the stale-lease pass listed. Its transition to FAILED
// (FailStalePromotedRun) re-checks, in the same statement, that the run is still promoted, PENDING with no
// sandbox and no lost mark, and that its start has still not touched its lease for queueLeaseStale by the
// database's clock: a start whose heartbeat landed after the list keeps its run. Only a won transition
// sets the hint, revokes and finishes the output (failedRunEffects); the caller audits it. A failed write
// is audited as failAndRevoke audits one, and the next sweep tries again.
func (s *Server) failStaleStart(ctx context.Context, qs queueStore, runID uuid.UUID) (bool, error) {
	applied, err := qs.FailStalePromotedRun(ctx, runID, queueLeaseStale)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: fail a stale promoted run; the next sweep tries again",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.fail",
			runID.String(), "failure", mustJSON(map[string]any{"from": string(types.RunPending), "error": auditStepStaleStart})))
		return false, err
	}
	s.runStateMoved(runID, types.RunPending, types.RunFailed, applied)
	if applied {
		s.failedRunEffects(ctx, runID, types.RunPending, queueStartLostHint, true)
	}
	return applied, nil
}

// queueStartLostHint is the line under the FAILED badge of a promoted run whose start died.
const queueStartLostHint = "This run left the queue, but the server that was starting it stopped before it came up. Start it again."

// queueRefusalCapture is the ResponseWriter a create path with no client to answer writes to: a replayed
// fold's refusal becomes the queued run's end reason, and a workload launch (launchWorkload) reads either
// the 201 it captured or the refusal it records.
type queueRefusalCapture struct {
	header http.Header
	status int
	body   []byte
}

func newQueueRefusalCapture() *queueRefusalCapture {
	return &queueRefusalCapture{header: http.Header{}}
}

func (c *queueRefusalCapture) Header() http.Header { return c.header }
func (c *queueRefusalCapture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func (c *queueRefusalCapture) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.body = append(c.body, b...)
	return len(b), nil
}

// refused reports whether the fold wrote an answer, and the reason and sentence it carried.
func (c *queueRefusalCapture) refused() (reason, msg string, ok bool) {
	if c.status == 0 {
		return "", "", false
	}
	var body errorBody
	_ = json.Unmarshal(c.body, &body) //nolint:errcheck // a refusal with no readable body is still a refusal
	return body.Reason, body.Error, true
}
