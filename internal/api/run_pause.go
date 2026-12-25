// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Pause and resume. When nobody is at a run its agent container is frozen in place (runner.Freezer) and the run keeps
// its RunState, memory, files and proxy. Only the agent is frozen: the proxy keeps renewing its token and answering
// decisions, and a paused run is not contained (kill still is).
// active_at is the presence clock. A person typing or opening an exec moves it (and thaws a paused run first); the
// agent's egress decisions and the bytes its proxy moves move it too, but never thaw: the agent cannot act while frozen,
// so anything arriving then is traffic already in flight.
// A run pauses on one of two rules, and only on a confinement class whose freeze is verified
// (runner.Capabilities.Freeze); an unverified or unknown class is never paused:
//   - waiting: it has an open request, and nothing has happened for pauseWaitingAfter;
//   - idle: its profile set pause_idle_after_sec, it has no open request, nothing has happened for that long (floored at
//     pauseDelayFloor), and its CPU is quiet. A run with an open request pauses only as waiting, whose close path
//     resumes it.

const (
	// pauseWaitingAfter is how long a run with an open request waits, with
	// nothing happening, before it pauses.
	pauseWaitingAfter = 900 * time.Second
	// pauseDelayFloor is the shortest quiet period that ever pauses a run:
	// longer than the longest egress hold (600 s) plus the touch debounce. A
	// credential re-auth hold can run to 1800 s (WARDYN_CREDENTIAL_REAUTH_TIMEOUT's
	// ceiling), past this floor; the rules cover it instead: its request is open,
	// so the idle rule never pauses the run, and the waiting rule counts it only
	// once it is older than store.ReauthHoldMax, when the hold is over.
	pauseDelayFloor = 630 * time.Second
	// presenceStampEvery coalesces active_at writes to one per run per minute.
	// It is far below pauseDelayFloor, so a run stamped within it is never a
	// pause candidate.
	presenceStampEvery = 60 * time.Second
	// idleSamplesPerTick bounds the CPU reads one sweep makes on a substrate
	// that charges a read per run; the candidates, the pause's and the
	// auto-stop's together, are taken round-robin, so every one is read in turn.
	idleSamplesPerTick = 4
	// idleQuietCorePercent is the CPU use, as a percent of one core, below
	// which a run counts as quiet: the one threshold the idle pause and the
	// auto-stop's CPU signal (run_activity.go) share.
	idleQuietCorePercent = 10.0
)

// pauseRuntimeCallTimeout bounds one freeze, or one thaw with its status read, that a pause, a resume or a
// settle makes under the run's lock: a runtime that stops answering holds neither that lock nor the watcher
// tick past it. It is the bound the compensation already puts on the same calls.
var pauseRuntimeCallTimeout = pauseCompensateTimeout

// pauseClocks is the process-local state the pause keeps: the two stamp
// debounces, the failed-thaw backoffs and the idle round-robin cursor. Presence
// and agent activity are debounced apart, so an agent stamp never swallows the
// stamp that tells a person's keystroke the run is paused.
type pauseClocks struct {
	mu        sync.Mutex
	presence  map[uuid.UUID]time.Time
	activity  map[uuid.UUID]time.Time
	thawRetry map[uuid.UUID]thawBackoff
	cursor    uuid.UUID
	probes    map[uuid.UUID]*probeState
	diskRoot  map[uuid.UUID]diskRootSample
	denied    map[uuid.UUID]time.Time // the pause a refused resume already audited (firstDenial)
	// When pruneStale last swept presence, activity, diskRoot and thawRetry.
	presenceSwept, activitySwept, diskRootSwept, thawRetrySwept time.Time
}

// thawRetryFloor is the first wait before an input retries a thaw that failed;
// each failure after it doubles the wait, up to presenceStampEvery.
const thawRetryFloor = time.Second

// thawBackoff is one run whose thaw failed: next is the earliest an input
// retries it, wait the interval that failure set.
type thawBackoff struct {
	next time.Time
	wait time.Duration
}

// thawGate reports whether a failed thaw of id is outstanding, and whether its
// backoff still holds at now. A backoff that has come due is reserved for the
// caller before it is reported, so concurrent inputs at that moment make one
// attempt between them, not one each.
func (c *pauseClocks) thawGate(id uuid.UUID, now time.Time) (pending, hold bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.thawRetry[id]
	if !ok {
		return false, false
	}
	if now.Before(b.next) {
		return true, true
	}
	b.next = now.Add(b.wait)
	c.thawRetry[id] = b
	return true, false
}

// thawFailed notes a failed thaw (or a failed read of the paused run) of id and
// sets when the next input retries it. now is read after the attempt, so a thaw
// slower than its wait still holds the next input for a full wait.
func (c *pauseClocks) thawFailed(id uuid.UUID, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.thawRetry == nil {
		c.thawRetry = map[uuid.UUID]thawBackoff{}
	}
	// A backoff due at least presenceStampEvery ago has no input waiting on it, and its run's stamp is due
	// again too, so dropping it changes no answer but the wait restarting at its floor.
	pruneStale(c.thawRetry, func(b thawBackoff) time.Time { return b.next }, presenceStampEvery, now, &c.thawRetrySwept)
	wait := thawRetryFloor
	if b, ok := c.thawRetry[id]; ok {
		wait = min(b.wait*2, presenceStampEvery)
	}
	c.thawRetry[id] = thawBackoff{next: now.Add(wait), wait: wait}
}

// thawDone forgets id's failed thaw: it was thawed, or found not paused.
func (c *pauseClocks) thawDone(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.thawRetry, id)
}

// probeState is one run's tally of Wardyn's own disk walks in flight and idle
// CPU samples in progress. The two must never overlap: a walk's CPU inside the
// sample's window is Wardyn's own probe read as the agent's activity.
type probeState struct{ walks, samples int }

// diskRootSample is the last root-filesystem walk's result for one run: kb is
// "" when the walk read nothing (it timed out), which is cached all the same so
// a sandbox too large to walk in time is not walked again by every poll.
type diskRootSample struct {
	kb string
	at time.Time
}

// runDiskRootTTL is how long a root walk's result stands in for a new one. The
// figure is an uncapped, informational one (the walk counts the image too), and
// a minute is well inside how fast it moves.
const runDiskRootTTL = time.Minute

// diskRootKeep is how long setRootSample keeps a sample once its map is large: a stale sample is still shown when a
// walk is refused (run_resources.go), so only one this old, from a run long gone quiet, is dropped.
const diskRootKeep = 10 * runDiskRootTTL

// probeWait is how often beginSample looks for the walks it is waiting out.
const probeWait = 10 * time.Millisecond

// beginWalk tallies one Sandbox-widget read of run id and reports whether it
// may walk a disk tree: not while an idle sample is under way. The read is
// counted either way, so a sample that opens after it waits it out. Always
// paired with endWalk.
func (c *pauseClocks) beginWalk(id uuid.UUID) (mayWalk bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.probe(id)
	p.walks++
	return p.samples == 0
}

// abandonedWalkGrace is how long a read whose request ended (a closed tab, the
// exec deadline) stays tallied: its `timeout 2 du` may still be running in the
// sandbox, so the sample waits that out too.
var abandonedWalkGrace = 2 * time.Second

// endWalk ends a read beginWalk counted. abandoned is true when the request
// ended before the read did.
func (c *pauseClocks) endWalk(id uuid.UUID, abandoned bool) {
	if abandoned {
		time.AfterFunc(abandonedWalkGrace, func() { c.endWalk(id, false) })
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.probe(id)
	p.walks--
	c.dropIdleProbe(id, p)
}

// beginSample claims run id's CPU window for an idle sample: no new walk starts
// from now, and it returns once the ones in flight have ended. False when ctx
// ended first; a true return must be paired with endSample.
func (c *pauseClocks) beginSample(ctx context.Context, id uuid.UUID) bool {
	c.mu.Lock()
	c.probe(id).samples++
	c.mu.Unlock()
	for {
		c.mu.Lock()
		drained := c.probe(id).walks == 0
		c.mu.Unlock()
		if drained {
			return true
		}
		select {
		case <-ctx.Done():
			c.endSample(id)
			return false
		case <-time.After(probeWait):
		}
	}
}

func (c *pauseClocks) endSample(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.probe(id)
	p.samples--
	c.dropIdleProbe(id, p)
}

// probe returns id's tally, creating it. Callers hold mu.
func (c *pauseClocks) probe(id uuid.UUID) *probeState {
	if c.probes == nil {
		c.probes = map[uuid.UUID]*probeState{}
	}
	p, ok := c.probes[id]
	if !ok {
		p = &probeState{}
		c.probes[id] = p
	}
	return p
}

// dropIdleProbe forgets a tally with nothing in it, so the map holds only runs
// with a walk or a sample in flight. Callers hold mu.
func (c *pauseClocks) dropIdleProbe(id uuid.UUID, p *probeState) {
	if p.walks == 0 && p.samples == 0 {
		delete(c.probes, id)
	}
}

// rootSample returns run id's last root walk and whether it is still inside
// runDiskRootTTL at now.
func (c *pauseClocks) rootSample(id uuid.UUID, now time.Time) (kb string, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.diskRoot[id]
	return d.kb, ok && now.Sub(d.at) < runDiskRootTTL
}

func (c *pauseClocks) setRootSample(id uuid.UUID, kb string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.diskRoot == nil {
		c.diskRoot = map[uuid.UUID]diskRootSample{}
	}
	pruneStale(c.diskRoot, func(d diskRootSample) time.Time { return d.at }, diskRootKeep, now, &c.diskRootSwept)
	c.diskRoot[id] = diskRootSample{kb: kb, at: now}
}

// stampDue reports whether id's last stamp is older than presenceStampEvery,
// in the presence clock or the agent-activity one.
func (c *pauseClocks) stampDue(presence bool, id uuid.UUID, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.clock(presence)[id]
	return !ok || now.Sub(last) >= presenceStampEvery
}

// stamped notes a stamp that reached the store. A failed write is never
// noted, so the next event retries it.
func (c *pauseClocks) stamped(presence bool, id uuid.UUID, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, swept := c.clock(presence), &c.activitySwept
	if presence {
		swept = &c.presenceSwept
	}
	pruneStale(m, stampTime, presenceStampEvery, now, swept)
	m[id] = now
}

// clock returns the map for one clock, creating it. Callers hold mu.
func (c *pauseClocks) clock(presence bool) map[uuid.UUID]time.Time {
	if c.presence == nil {
		c.presence, c.activity = map[uuid.UUID]time.Time{}, map[uuid.UUID]time.Time{}
	}
	if presence {
		return c.presence
	}
	return c.activity
}

// markPresent records that a person is at the run — typing into it, opening an
// exec, or pressing Resume — and thaws it first when it is paused. The error is
// only a paused run that could not be thawed.
func (s *Server) markPresent(ctx context.Context, runID uuid.UUID, actorType types.ActorType, principal, reason string) error {
	_, err := s.stampPresence(ctx, runID, actorType, principal, reason)
	return err
}

// stampPresence is markPresent, reporting whether it resumed the run.
//
// The stamp debounce keeps a healthy run to one write a window. It never
// swallows a thaw that is owed: a thaw that failed (or a read of the paused run
// that failed) is retried by the next input once its short backoff has passed,
// and reports its failure each time, so a person typing into a frozen agent is
// not left waiting out the whole window. An input inside the backoff does
// nothing and reports nothing; thawForExec still thaws directly then.
func (s *Server) stampPresence(ctx context.Context, runID uuid.UUID, actorType types.ActorType, principal, reason string) (bool, error) {
	pauser, ok := s.cfg.Store.(store.RunPauser)
	if !ok {
		return false, nil
	}
	now := s.cfg.Now()
	pending, hold := s.pause.thawGate(runID, now)
	if hold || (!pending && !s.pause.stampDue(true, runID, now)) {
		return false, nil
	}
	// On a bound of its own: thawForExec stamps under the run's lock, on a request's context.
	sctx, scancel := context.WithTimeout(ctx, heldStoreCallBound)
	paused, err := pauser.StampRunActive(sctx, runID)
	scancel()
	if err != nil {
		slog.WarnContext(ctx, "wardynd: stamping a run's presence failed",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false, nil
	}
	s.pause.stamped(true, runID, now)
	if !paused {
		s.pause.thawDone(runID)
		return false, nil
	}
	// The resume holds the run's operation lock like the pause does (pauseRun), so a stale
	// leader's freeze cannot land between its thaw and its clear. A held lock is a pause, a
	// resume or a person's thaw in flight: skip, and let the next input retry past its backoff.
	ctx, unlock, ok := s.tryLockRunOp(ctx, runID)
	if !ok {
		s.pause.thawFailed(runID, s.cfg.Now())
		return false, nil
	}
	defer unlock()
	run, err := s.getRunHeld(ctx, runID)
	if err == nil && !runLive(run) {
		s.pause.thawDone(runID) // ended or kept since the stamp: no thaw owed (runLive)
		return false, nil
	}
	if err == nil {
		if perr := personPauseRefusal(run, reason); perr != nil {
			if errors.Is(perr, errRunPausedByPerson) {
				s.pause.thawFailed(runID, s.cfg.Now()) // typed input does not take the lock on every key
			}
			return false, perr
		}
		err = s.resumeRun(ctx, pauser, run, actorType, principal, reason)
	}
	if err != nil {
		s.pause.thawFailed(runID, s.cfg.Now())
		return false, err
	}
	s.pause.thawDone(runID)
	return true, nil
}

// thawForExec is markPresent for a path about to exec into the sandbox, given the run it just read: a paused run is
// thawed whatever the stamp debounce says, because the daemon refuses an exec into a paused container. A run that reads
// paused is read again under the lock first, and thawed only while still paused and live (runLive), as stampPresence's
// own resume is. A run no longer live is no thaw owed (nil): the caller's read under the run's start lock (lockStart)
// refuses it.
// The thaw takes the run's operation lock, as a pause does (pauseRun), so a person's thaw never lands inside a pause's
// freeze, mark or compensation. Its callers are request doors that hold no other lock. Every other resume takes it too:
// the sign-in resolvers, which hold a sign-in lock the run lock must precede (db.LockOrder), hand their run ids back and
// resume after releasing it.
func (s *Server) thawForExec(ctx context.Context, run types.AgentRun, actorType types.ActorType, principal, reason string) error {
	ctx, unlock, err := s.lockRunOp(ctx, run.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if resumed, err := s.stampPresence(ctx, run.ID, actorType, principal, reason); err != nil || resumed {
		return err
	}
	// A row that is not paused does not prove a running agent: a pause that died between its freeze and its mark
	// left only its settle record to say so (pauseRun).
	if err := s.settleOwedPause(ctx, run.ID); err != nil {
		return err
	}
	pauser, ok := s.cfg.Store.(store.RunPauser)
	if !ok || run.PausedAt == nil {
		return nil
	}
	if run, err = s.getRunHeld(ctx, run.ID); err != nil || run.PausedAt == nil || !runLive(run) {
		return err
	}
	if err := personPauseRefusal(run, reason); err != nil {
		return err
	}
	return s.resumeRun(ctx, pauser, run, actorType, principal, reason)
}

// runLive reports whether run, read under its operation lock, is one a person's presence may resume: RUNNING and not
// kept. resumeRun refuses a run that is not (errResumeRunNotLive), as stampPresence and thawForExec do before it:
// a run that ended, or was kept, since an earlier read may keep its sandbox for a computer folder's pass back.
func runLive(run types.AgentRun) bool { return run.State == types.RunRunning && !runIsKept(run) }

// noteAgentActive moves the presence clock for the agent's own activity: an
// egress decision, or the proxy reporting bytes moved. It never thaws.
func (s *Server) noteAgentActive(ctx context.Context, runID uuid.UUID) {
	pauser, ok := s.cfg.Store.(store.RunPauser)
	if !ok {
		return
	}
	now := s.cfg.Now()
	if !s.pause.stampDue(false, runID, now) {
		return
	}
	if _, err := pauser.StampRunActive(ctx, runID); err == nil {
		s.pause.stamped(false, runID, now)
	}
}

// runPausedReadMsg is the run page widgets' answer for a paused run. They poll,
// and a poll is not a person, so reading never thaws a run (an open tab would
// otherwise keep it awake); the daemon would refuse the exec anyway.
const runPausedReadMsg = "Run is paused; resume it to read its sandbox"

// presenceReader calls mark before handing on bytes a person sent, so a paused
// run is thawed before they reach it.
type presenceReader struct {
	r    io.Reader
	mark func()
}

func (p presenceReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.mark()
	}
	return n, err
}

// approvalClosed resumes a paused run once it has no open request left: the
// agent has an answer to act on. Every writer that moves a request out of
// PENDING calls it; the pause sweep's backstop catches a pause whose
// request closed without one (the expiry sweeper, or a lock it could not take). It resumes an idle pause
// too: a request raised by traffic in flight when the run froze is still the
// agent's to answer.
//
// It takes the run's operation lock, as every pause and resume does, so it
// must not be called with a sign-in lock held (db.ErrLockOrder): a resolver
// under one returns the run id and its caller passes it to approvalsClosed
// once the lock is released.
func (s *Server) approvalClosed(ctx context.Context, runID uuid.UUID) {
	pauser, ok := s.cfg.Store.(store.RunPauser)
	if !ok {
		return
	}
	// Most runs are not paused: read before taking a lock connection. A person's pause is resumed only by Resume.
	if run, err := s.cfg.Store.GetRun(ctx, runID); err != nil || run.PausedAt == nil || !run.PausedReason.Automatic() {
		return
	}
	ctx, unlock, err := s.lockRunOp(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not take a run's lock to resume it after its request closed",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return
	}
	defer unlock()
	run, err := s.getRunHeld(ctx, runID)
	if err != nil || run.PausedAt == nil || !run.PausedReason.Automatic() {
		return
	}
	if open, err := heldRead(ctx, func(ctx context.Context) (bool, error) { return pauser.RunHasOpenRequest(ctx, runID) }); err != nil || open {
		return
	}
	_ = s.resumeRun(ctx, pauser, run, types.ActorSystem, "wardynd", "request_closed")
}

// approvalsClosed is approvalClosed for the run ids a resolver collected while it held a sign-in lock.
func (s *Server) approvalsClosed(ctx context.Context, runIDs []uuid.UUID) {
	for _, id := range runIDs {
		s.approvalClosed(ctx, id)
	}
}

// resumeClosedRun is the sweep's backstop resume of a paused run whose requests have all closed without a
// writer telling it: a waiting pause, or an idle pause that a request decided after it began (a request
// raised by traffic in flight when the run froze, whose closing could not take the run's lock). It takes
// the run's lock without waiting, as the sweep's pause does, and decides on the row it reads under it: the
// candidate listing may be older than a pause or resume that has since settled, so an idle pause is only
// the listed one, and a request opened since the listing keeps the run paused.
func (s *Server) resumeClosedRun(ctx context.Context, pauser store.RunPauser, c store.PauseCandidate) {
	ctx, unlock, ok := s.tryLockRunOp(ctx, c.Run.ID)
	if !ok {
		return
	}
	defer unlock()
	run, err := s.getRunHeld(ctx, c.Run.ID)
	if err != nil || run.PausedAt == nil {
		return
	}
	switch {
	case run.PausedReason == types.PauseWaiting:
	case run.PausedReason == types.PauseIdle && c.RequestDecidedSincePause &&
		c.Run.PausedAt != nil && run.PausedAt.Equal(*c.Run.PausedAt):
	default:
		return
	}
	if open, err := heldRead(ctx, func(ctx context.Context) (bool, error) { return pauser.RunHasOpenRequest(ctx, run.ID) }); err != nil || open {
		return
	}
	_ = s.resumeRun(ctx, pauser, run, types.ActorSystem, "wardynd", "request_closed")
}

// errResumeRunNotLive is resumeRun's answer for a run that is no longer RUNNING, is kept, or is past its lifetime
// (runPastLifetime): it thaws nothing, clears nothing and writes no row. A kill or stop that won the terminal write while the run was paused leaves
// its pause mark, and the sandbox when the stop failed to remove it, for a later request-closed resume to find.
var errResumeRunNotLive = errors.New("the run is no longer running")

// errResumedSandboxGone is resumeRun's answer when the thaw succeeded but the
// sandbox is no longer running: a thaw of a missing container is a no-op
// success, so it is the status re-read that tells the two apart.
var errResumedSandboxGone = errors.New("the run's sandbox is not running")

// resumeRun thaws a paused run, re-reads its sandbox's status, then clears its
// pause. Thawing first means a failure leaves the run marked paused, so the
// next input (after its short backoff), Resume or exec tries again, and the
// sweep too for a waiting pause with no request open; clearing first could
// leave a frozen agent nobody knows about. The re-read keeps a vanished sandbox from
// reading as a resumed run: its pause stays until the watcher or the
// reconciler settles the run. The thaw's intent is the run's settle record
// (notePauseIntent), written first and cleared once the row reads resumed, so
// the pause sweep freezes again a sandbox whose resume stopped in between; a
// resume that cannot record it thaws nothing. The owner's authority is
// re-checked before the thaw (resumeRefusal): a refusal thaws nothing. run is the row its caller read under the run's operation lock,
// and a run that is not live (runLive) is refused first, before any thaw, clear or row.
func (s *Server) resumeRun(ctx context.Context, pauser store.RunPauser, run types.AgentRun,
	actorType types.ActorType, principal, reason string) error {
	if err := s.refuseMoveInFlight(ctx, run.ID); err != nil {
		return err
	}
	if !runLive(run) {
		return errResumeRunNotLive
	}
	if past, err := s.runPastLifetime(ctx, run); err != nil || past {
		if err == nil {
			err = errResumeRunNotLive
		}
		return err
	}
	data := map[string]any{"reason": reason, "paused_reason": run.PausedReason, "paused_at": run.PausedAt}
	if err := s.resumeRefusal(ctx, run, actorType, principal, data); err != nil {
		return err
	}
	var intent time.Time
	var wrote bool
	if f, ok := s.cfg.Runner.(runner.Freezer); ok && run.SandboxRef != "" {
		if intent, wrote, ok = s.notePauseIntent(ctx, run.ID); !ok {
			return errPauseIntentUnwritten
		}
		tctx, cancel := context.WithTimeout(ctx, pauseRuntimeCallTimeout)
		err := f.ThawSandbox(tctx, run.SandboxRef)
		if err == nil {
			err = s.thawedSandboxRunning(tctx, run.SandboxRef)
		}
		ended := tctx.Err() != nil
		cancel()
		if err != nil && !errors.Is(err, runner.ErrFreezeUnsupported) {
			if ended {
				// A thaw its context ended may still land in the runtime, under a row that stays paused. The settle
				// record leaves it to the pause sweep, which freezes a sandbox whose row is paused (settlePauses).
				nctx, ncancel := context.WithTimeout(context.WithoutCancel(ctx), pauseCompensateTimeout)
				s.notePauseSettleOrRetry(nctx, run.ID)
				ncancel()
			}
			data["error"] = err.Error() // a sandbox that is gone is a sentence the code wrote
			if !errors.Is(err, errResumedSandboxGone) {
				data["error"] = auditStep(ctx, auditStepThawAgent, err, slog.String("run_id", run.ID.String()))
			}
			s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.resume",
				run.ID.String(), "failure", mustJSON(data)))
			return err
		}
	}
	cleared, err := heldWrite(ctx, func(ctx context.Context) (bool, error) { return pauser.ClearRunPaused(ctx, run.ID) })
	if err != nil {
		return err // the thaw's record stays: the sweep moves the sandbox to whatever the row then reads
	}
	if wrote {
		heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.clearPauseSettle(ctx, run.ID, intent) })
	}
	s.pause.dropDenial(run.ID)
	if cleared {
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.resume",
			run.ID.String(), "success", mustJSON(data)))
	}
	return nil
}

// runPastLifetime reports whether run's lifetime has run out on the database's clock, by the lease sweep's own
// rules (leaseRun): lifetimeEndDue, or an end time reached, which the sweep ends or kills the run at. A paused
// run the sweep has not reached yet is not thawed to run past it. A clock that cannot be read is an error, as the
// sweep's is: nothing is thawed, and the next resume reads it again.
func (s *Server) runPastLifetime(ctx context.Context, run types.AgentRun) (bool, error) {
	if run.EndsAt == nil && run.LifetimeCapAt == nil {
		return false, nil
	}
	now, err := heldRead(ctx, s.dbNow)
	if err != nil {
		return false, err
	}
	if _, due := lifetimeEndDue(run, now); due {
		return true, nil
	}
	return run.EndsAt != nil && !now.Before(*run.EndsAt), nil
}

// thawedSandboxRunning re-reads a just-thawed sandbox's status: nil only when
// it is RUNNING.
func (s *Server) thawedSandboxRunning(ctx context.Context, ref string) error {
	st, err := s.cfg.Runner.Status(ctx, ref)
	if err != nil {
		return err
	}
	if st.State != types.RunRunning {
		return fmt.Errorf("%w (state=%s)", errResumedSandboxGone, st.State)
	}
	return nil
}

// sweepRunPauses is one pass of the pause over every live run: settle the ones
// a pause or its compensation left unsettled (settlePauses), pause the ones nobody is
// at, and resume a paused one whose requests have all closed. Every
// write is a conditional UPDATE. With a SweeperLease only the elected leader
// sweeps, its context ends when the lease is lost, and its epoch fences each
// pause (pauseRun).
func (s *Server) sweepRunPauses(ctx context.Context) error {
	pauser, ok := s.cfg.Store.(store.RunPauser)
	if !ok || s.cfg.Runner == nil {
		return nil
	}
	_, canFreeze := s.cfg.Runner.(runner.Freezer)
	ctx, end, ok := s.beginLeaderSweep(ctx)
	if !ok {
		sweephealth.NotOwner(ctx)
		return nil
	}
	defer end()
	s.sweepStaleResumes(ctx)
	if canFreeze {
		s.settlePauses(ctx, s.cfg.Runner.(runner.Freezer))
	}
	cands, now, err := pauser.ListPauseCandidates(ctx)
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = s.cfg.Now()
	}
	var (
		freeze  map[types.ConfinementClass]bool
		idle    []types.AgentRun
		stop    []types.AgentRun
		capsErr error
		signins map[uuid.UUID]bool
	)
	freezable := func(run types.AgentRun) bool {
		if freeze, remote := s.targetFreeze(ctx, run); remote {
			return freeze[run.ConfinementClass]
		}
		if freeze == nil && capsErr == nil {
			var caps runner.Capabilities
			caps, capsErr = s.cfg.Runner.Capabilities(ctx)
			freeze = caps.Freeze
		}
		// Fail closed: no capability read, or a class absent from the map, is
		// a class nobody verified a freeze on.
		return capsErr == nil && freeze[run.ConfinementClass]
	}
	for _, c := range cands {
		run := c.Run
		if autoStopCandidate(run, now) {
			s.activity.noteAutoStop()
			stop = append(stop, run)
		}
		if !canFreeze {
			continue
		}
		if run.PausedAt != nil {
			// A waiting pause is the backstop's once no request is open. An idle
			// pause is marked with no request open, so no open request is the state
			// it paused in, not a reason to wake: only one decided after the pause
			// began is.
			if !c.OpenRequest && (run.PausedReason == types.PauseWaiting ||
				run.PausedReason == types.PauseIdle && c.RequestDecidedSincePause) {
				s.resumeClosedRun(ctx, pauser, c)
			}
			continue
		}
		if s.inDesktopSignin(ctx, &signins, run.ID) {
			continue // a freeze would stop the person's display (run_desktop_signin.go)
		}
		if run.MachineKind == types.MachineWindowsVM {
			continue // not freezable: a freeze stops the QEMU container under a person who may be at its desktop
		}
		quiet := now.Sub(activeSince(run))
		switch {
		case c.WaitingRequest && quiet >= pauseWaitingAfter && freezable(run):
			s.pauseRun(ctx, pauser, run, types.PauseWaiting, quiet)
		case !c.OpenRequest && run.RunLimits.PauseIdleAfterSec > 0 &&
			quiet >= max(time.Duration(run.RunLimits.PauseIdleAfterSec)*time.Second, pauseDelayFloor) &&
			freezable(run):
			idle = append(idle, run)
		}
	}
	s.actOnCPU(ctx, pauser, now, idle, stop)
	return nil
}

// actOnCPU reads the CPU of every run the sweep has a use for, once, and acts
// on the reading twice: a quiet pause candidate is paused, and a busy
// auto-stop candidate has its idle clock bumped. One reading and one threshold
// (idleQuietCorePercent) feed both, so a run is never paused as quiet and kept
// from the reaper as busy. A run with no reading is left alone, which is the
// pause's rule too: a run is never paused on a reading nobody took.
func (s *Server) actOnCPU(ctx context.Context, pauser store.RunPauser, now time.Time, idle, stop []types.AgentRun) {
	runs := slices.CompactFunc(slices.SortedFunc(slices.Values(slices.Concat(idle, stop)), func(a, b types.AgentRun) int {
		return strings.Compare(a.ID.String(), b.ID.String())
	}), func(a, b types.AgentRun) bool { return a.ID == b.ID })
	if smp, ok := s.cfg.Runner.(runner.ActivitySampler); ok && !smp.BatchSample() {
		runs = s.nextIdleSamples(runs)
	}
	readings := s.sampleRunCPU(ctx, runs)
	for _, run := range idle {
		if pct, ok := readings[run.ID]; ok && pct < idleQuietCorePercent {
			s.pauseRun(ctx, pauser, run, types.PauseIdle, now.Sub(activeSince(run)))
		}
	}
	for _, run := range stop {
		if pct, ok := readings[run.ID]; ok && pct >= idleQuietCorePercent {
			// TouchRun refuses a terminal run in SQL, so a run that ended since
			// the listing is not given a longer life by this reading.
			_ = s.cfg.Store.TouchRun(ctx, run.ID)
		}
	}
}

// activeSince is when anything last happened in run: its presence clock, or
// its creation for a run nothing has stamped yet.
func activeSince(run types.AgentRun) time.Time {
	if run.ActiveAt != nil {
		return *run.ActiveAt
	}
	return run.CreatedAt
}

// nextIdleSamples picks up to idleSamplesPerTick runs, round-robin by id from
// where the last pass stopped, so a large idle set is read in turn instead of
// the same few every pass.
func (s *Server) nextIdleSamples(runs []types.AgentRun) []types.AgentRun {
	if len(runs) <= idleSamplesPerTick {
		return runs
	}
	slices.SortFunc(runs, func(a, b types.AgentRun) int { return strings.Compare(a.ID.String(), b.ID.String()) })
	s.pause.mu.Lock()
	defer s.pause.mu.Unlock()
	start, _ := slices.BinarySearchFunc(runs, s.pause.cursor.String(), func(r types.AgentRun, c string) int {
		if r.ID.String() <= c {
			return -1
		}
		return 1
	})
	out := make([]types.AgentRun, 0, idleSamplesPerTick)
	for i := range idleSamplesPerTick {
		out = append(out, runs[(start+i)%len(runs)])
	}
	s.pause.cursor = out[len(out)-1].ID
	return out
}

// pauseRun freezes run, then marks it paused. Before the freeze it reads the run again under the lock (pauseStillDue),
// so a command admitted since the sample is not frozen. Freezing first and marking with a compare on the presence clock
// means a keystroke, or the request closing, between the sweep's read and the mark wins: the mark fails and the agent is
// thawed again. Under a SweeperLease a stale leader can run this beside the current one, so a failed mark is not proof
// nobody holds the pause (the other leader's mark may have won, and thawing would undo it): the compensation re-reads the
// run and leaves a paused run frozen. The epoch fences the two steps that start a pause (a superseded leader neither
// freezes nor marks) but not the compensation's read-then-thaw: the run's operation lock serializes freeze, mark and
// compensation across replicas, a pause that finds it held is skipped for the next sweep, and the compensation proves it
// holds the lock around its thaw (undoFreeze). A process that dies between freeze and mark leaves a frozen sandbox under
// a row that is not paused, so the pause records its intent first, as the run's settle record, and freezes nothing
// without it (notePauseIntent); the sweep (settlePauses) or a person's thaw (thawForExec) then moves the sandbox to its
// row. The pause deletes the record once the mark lands, only when it wrote it; a failed freeze leaves it to the sweep.
func (s *Server) pauseRun(ctx context.Context, pauser store.RunPauser, run types.AgentRun, reason types.PauseReason, quiet time.Duration) {
	if !s.leaseCurrent(ctx) {
		return
	}
	pass := ctx
	ctx, unlock, ok := s.tryLockRunOp(ctx, run.ID)
	if !ok {
		return
	}
	defer unlock()
	if !pauseStillDue(ctx, pauser, run) {
		return // the run moved since the sample: the next sweep judges it again
	}
	_, _ = s.freezeAndMark(ctx, pass, run, freezeMark{
		reason: reason, actorType: types.ActorSystem, principal: "wardynd",
		data: map[string]any{"quiet_sec": int64(quiet.Seconds()), "active_at": run.ActiveAt},
		mark: func(ctx context.Context) (bool, error) {
			return pauser.MarkRunPaused(ctx, run.ID, reason, run.ActiveAt)
		},
	})
}

// freezeMark is one freeze's mark and its run.pause row: the sweep's MarkRunPaused or a person's MarkRunPausedBy.
type freezeMark struct {
	reason    types.PauseReason
	actorType types.ActorType
	principal string
	data      map[string]any // the row's data beyond reason, method and flush
	mark      func(context.Context) (bool, error)
}

// freezeOutcome is what freezeAndMark did: the flush's outcome, and the settle record it holds (wrote: this call's).
type freezeOutcome struct {
	flush  string
	intent time.Time
	wrote  bool
}

// errPauseIntentUnwritten is freezeAndMark's and resumeRun's answer when their intent could not be recorded: nothing was
// frozen or thawed.
var errPauseIntentUnwritten = errors.New("the pause or resume could not record its intent")

// freezeAndMark is pauseRun's freeze under the run's lock held on ctx: intent, flush, freeze, mark, then the run.pause
// row and the Azure DevOps revoke, else the compensation (undoFreeze) on pass. nil once the mark landed; a mark that
// did not apply is errResumeRunNotLive, and a freeze the runtime cannot make is runner.ErrFreezeUnsupported.
func (s *Server) freezeAndMark(ctx, pass context.Context, run types.AgentRun, m freezeMark) (freezeOutcome, error) {
	var out freezeOutcome
	var ok bool
	if out.intent, out.wrote, ok = s.notePauseIntent(ctx, run.ID); !ok {
		return out, errPauseIntentUnwritten
	}
	out.flush, _ = s.flushAgent(ctx, run, flushSync)
	f := s.cfg.Runner.(runner.Freezer)
	fctx, fcancel := context.WithTimeout(ctx, pauseRuntimeCallTimeout)
	ferr := f.FreezeSandbox(fctx, run.SandboxRef)
	ended := fctx.Err() != nil
	fcancel()
	if ferr != nil {
		if !errors.Is(ferr, runner.ErrFreezeUnsupported) {
			slog.WarnContext(ctx, "wardynd: pausing a run failed",
				slog.String("run_id", run.ID.String()), slog.Any("err", ferr))
		}
		if ended {
			// A freeze its context ended may still land in the runtime, and nothing marks it. The settle
			// record leaves it to the pause sweep, which thaws a sandbox whose row is not paused (settlePauses).
			nctx, ncancel := context.WithTimeout(context.WithoutCancel(pass), pauseCompensateTimeout)
			defer ncancel()
			s.notePauseSettleOrRetry(nctx, run.ID)
		}
		// Any other error keeps the record too: a reply lost on its way back can hide a freeze that landed.
		return out, ferr
	}
	applied, err := false, error(nil)
	if s.leaseCurrent(ctx) {
		applied, err = heldWrite(ctx, m.mark)
	}
	if err == nil && applied {
		data := map[string]any{"reason": m.reason, "method": "freeze", "flush": out.flush}
		maps.Copy(data, m.data)
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, m.actorType, m.principal, "run.pause",
			run.ID.String(), "success", mustJSON(data)))
		if out.wrote {
			heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.clearPauseSettle(ctx, run.ID, out.intent) })
		}
		// A paused run holds no Azure DevOps token; its resume creates one.
		// After the mark, so a resolve racing it sees the pause and creates none.
		heldCall(ctx, heldRevokeBound, func(ctx context.Context) { s.revokeRunPATs(ctx, run.ID, adoPATRevokePause) })
		return out, nil
	}
	// The compensation outlives a lease lost mid-pass: a freeze must not be
	// left behind because the sweep's context ended between freeze and thaw.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(pass), pauseCompensateTimeout)
	defer cancel()
	s.undoFreeze(cctx, ctx, f, run, m.reason, out.intent, out.wrote)
	if err == nil {
		err = errResumeRunNotLive
	}
	return out, err
}

// pauseStillDue re-reads run under its operation lock, from the store the mark writes, and reports whether the
// pause it was sampled for may still freeze it: RUNNING, not kept, not paused, and its presence clock where the
// sample read it. A command admitted between the sample and the lock moved that clock (thawForExec stamps it
// under this lock), so it is never frozen; the mark's compare after the freeze still guards a stamp that lands
// later. A read that fails freezes nothing. A store that cannot read a run leaves only the mark's compare.
func pauseStillDue(ctx context.Context, pauser store.RunPauser, run types.AgentRun) bool {
	rd, ok := pauser.(interface {
		GetRun(context.Context, uuid.UUID) (types.AgentRun, error)
	})
	if !ok {
		return true
	}
	cur, err := heldRead(ctx, func(ctx context.Context) (types.AgentRun, error) { return rd.GetRun(ctx, run.ID) })
	if err != nil {
		return false
	}
	same := cur.ActiveAt == nil && run.ActiveAt == nil || cur.ActiveAt != nil && run.ActiveAt != nil && cur.ActiveAt.Equal(*run.ActiveAt)
	return same && cur.PausedAt == nil && runLive(cur)
}

// handleResumeRun serves POST /runs/{id}/resume: the person presses Resume.
// Owner or super admin, like the run's end: thawing a foreign run keeps its
// sandbox busy, a write outside the security tier's inspect-or-stop.
func (s *Server) handleResumeRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSuperAdmin)
	if !ok || s.adoptedRunDoorRefusal(r.Context(), run, "resume").write(s, w, r) {
		return
	}
	if run.State != types.RunRunning || runIsKept(run) || run.SandboxRef == "" {
		writeErrorReason(w, http.StatusConflict, reasonRunResumeNotRunning, "run is not running; there is nothing to resume (state="+string(run.State)+")")
		return
	}
	if run.PausedReason.Kind() == types.PauseStop {
		s.answerResumeStopped(w, r, run)
		return
	}
	actorType, principal := actorFromRequest(r)
	if err := s.thawForExec(r.Context(), run, actorType, principal, "resume"); err != nil {
		if refused := (*errResumeRefused)(nil); errors.As(err, &refused) {
			writeErrorReason(w, refused.ref.status, refused.ref.reason, refused.ref.msg)
			return
		}
		writeErrorReason(w, http.StatusBadGateway, reasonRunResumeFailed, "resuming the run failed; try again")
		return
	}
	// The pause a newer person or sweep landed after the thaw is the answer, as for a stopped pause. The thaw is done
	// either way, so a re-read that fails leaves paused out (unknown) rather than refusing a resume that happened.
	paused, err := s.pausedAfterThaw(r.Context(), run.ID)
	if err != nil {
		slog.WarnContext(r.Context(), "wardynd: a resumed run's pause state could not be read back", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		writeJSON(w, http.StatusOK, map[string]any{"id": run.ID})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": run.ID, "paused": paused})
}

// pausedAfterThaw reports whether run id reads paused now, after a thaw released its lock: a pause that landed
// since is the run's state, and the answer to a Resume must say so.
func (s *Server) pausedAfterThaw(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, resumeClaimReadBound)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(ctx, id)
	if err != nil {
		return false, err
	}
	return cur.PausedAt != nil, nil
}

// handleInternalActivity serves POST /internal/activity: the proxy reporting
// that bytes moved on one of the run's tunnel or MITM streams, or its plain via_org requests, in the last
// minute, so a long download or a model stream in I/O wait is not "nobody
// there". The run is the verified token's, never one the caller names.
func (s *Server) handleInternalActivity(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	s.noteAgentActive(r.Context(), claims.RunID)
	w.WriteHeader(http.StatusNoContent)
}
