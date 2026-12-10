// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// One live sign-in sandbox per person.
//
// An ABORTED sign-in run outlives the retry: nothing on the client ends it (a pane that unmounts without Cancel leaves one
// every time), it lives to harnessLoginIdleCap with `aws sso login` still polling, and when the human approves in the old
// tab the old run's helper PUTs its capture, possibly after the new run's. The new run then sees a row stamped with
// SOMEONE ELSE'S run id and refuses a credential that works.
//
// So a NEW sign-in ends that person's older ones, before the new run is created, in the one place every client path goes
// through. It is server-side because a client-side kill misses a closed tab or a second browser, and it races the
// concurrency quota (a member at max_concurrent_runs 1 would be refused by their own orphan). It is deliberately narrow:
// the CALLER'S OWN runs, of the login task, on the same agent. It is not a sweep and never touches anyone else's run.
const (
	// supersedeReasonNewLogin rides the superseded run's run.kill DATA (see
	// docs/AUDIT-ACTIONS.md `run.kill`). It is carried OUTSIDE the cascade's
	// error map on purpose: that map is what decides outcome=failure, so a
	// reason put in it would audit every supersede as a failed kill and add a
	// run.revoke row for a run that was torn down perfectly.
	supersedeReasonNewLogin = "superseded_by_new_login"
	// signInCapturedReason rides the run.kill DATA of a sign-in run the server
	// ended itself once its capture was stored (ssotoken.go), for the same
	// reason as supersedeReasonNewLogin: outside the error map, so a clean kill
	// audits success.
	signInCapturedReason = "sign_in_captured"
	// supersedeCASAttempts bounds the re-read below. The only way the KILLED CAS
	// loses is a dispatch forward-transition (PENDING->STARTING->RUNNING) landing
	// between the read and the write, which can happen at most twice for one run
	// and never repeatedly — a bound, not a retry policy.
	supersedeCASAttempts = 3
	// signInBusyRefusal is the 503 a sign-in launch or capture answers when the
	// per-person lock could not be taken in time.
	signInBusyRefusal = "Another sign-in is in progress, so this one was not started or saved; try again in a moment"
	// signInUnserializedReasonNoCapacity is auth.signin_unserialized's one
	// reason: the pool could not spare a connection for the lock.
	signInUnserializedReasonNoCapacity = "lock_no_capacity"
)

// errSignInBusy is lockLoginSupersede's refusal: the lock exists and could not
// be taken, so the work it guards must not run.
var errSignInBusy = errors.New("another sign-in is in progress")

// lockLoginSupersede serializes ONE person's sign-in launches — and the credential capture that belongs to one — across
// replicas, and returns the release the caller MUST defer.
//
// Why a lock, when supersedeOlderLoginRuns's total order needs none: created_at is stamped in-process BEFORE the insert, so
// a launch that stalls between the two inserts an EARLIER timestamp than a later sibling, neither is KILLED, and two live
// sandboxes can each capture a ~1yr AWS SSO session. Holding the lock across both passes and the insert removes that.
// SESSION-scoped because the span is two passes around CreateRun, not one transaction. KEYED BY ACTOR, not credential
// scope: under the `shared` roster scope.owner is EMPTY for every sign-in.
// FAILS CLOSED on a wait (#505): every arm is BOUNDED (db.LoginSupersedeLockWait 5s, pool borrow 250ms) and an expired
// wait is errSignInBusy, nothing started or stored. Unlocked proceed only for a store without the seam and
// store.ErrLoginLockNoCapacity, which is audited as auth.signin_unserialized. The hold pins ONE pool connection and
// db.AdvisoryLockKeyed gates the process to a single hold; a connection per sign-in wedged the daemon at pool_max_conns=3.
func (s *Server) lockLoginSupersede(ctx context.Context, actor string, runID uuid.UUID) (release func(), err error) {
	noop := func() {}
	if s.cfg.Store == nil || actor == "" {
		return noop, nil
	}
	locker, ok := s.cfg.Store.(store.LoginLocker)
	if !ok {
		slog.WarnContext(ctx, "wardynd: this store cannot serialize concurrent sign-ins; proceeding unlocked")
		return noop, nil
	}
	unlock, err := locker.LockLoginSupersede(ctx, actor)
	if errors.Is(err, store.ErrLoginLockNoCapacity) {
		slog.WarnContext(ctx, "wardynd: could not serialize this person's concurrent sign-ins; proceeding unlocked",
			slog.Any("error", err))
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "auth.signin_unserialized",
			actor, "failure", mustJSON(map[string]any{"reason": signInUnserializedReasonNoCapacity})))
		return noop, nil
	}
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not serialize this person's concurrent sign-ins; refusing",
			slog.Any("error", err))
		return nil, errSignInBusy
	}
	return unlock, nil
}

// supersedeCallerLoginRuns kills actor's other non-terminal login runs on this agent. Called by launchHarnessLoginRun BEFORE
// newStepRun, where the concurrency quota is counted (stepRunCeilingLimits -> CountActiveRunsBy): the kill wins the KILLED
// state change synchronously, so the orphan's slot is free by the time the new run asks.
//
// Best effort by design — it never returns an error and never blocks the launch: a person locked out of their own sign-in
// by a failed store read is worse off than one whose stale sandbox outlives the retry. The capture PUT has its own belt:
// handleUploadSSOToken refuses a KILLED run (reasonCaptureRunKilled), because /internal/sso-token/ stays usable by a
// terminal run for five minutes. Failures are logged and audited (the run.kill row carries the failing step).
func (s *Server) supersedeCallerLoginRuns(ctx context.Context, actor, agent string, newRunID uuid.UUID) {
	if s.cfg.Store == nil || actor == "" {
		return
	}
	live, err := s.liveLoginRunsBy(ctx, actor, agent)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not look up this person's live sign-in sandboxes; not superseding",
			slog.String("agent", agent), slog.Any("error", err))
		return
	}
	for _, run := range live {
		s.supersedeOneLoginRun(ctx, run, actor, newRunID)
	}
}

// supersedeOneLoginRun claims the kill cascade's KILLED transition over one orphaned login run, re-reading on a lost CAS:
// the run may be mid-dispatch (PENDING->STARTING), and a supersede that shrugged at a lost CAS would leave the run it ends.
//
// It calls claimKillTransition, not killRunCascade, SYNCHRONOUSLY: the CAS re-read loop must see each attempt land before
// it retries. Once an attempt WINS, the slow half (KillSandbox under killCascadeTimeout, both revocations, the run.kill row
// — killTeardownTail) runs on a goroutine tracked by goBackground (server.go), so the POST answers without waiting and an
// orderly shutdown still waits for it. context.WithoutCancel because the request context dies long before the teardown is
// done. Panic-safe (recover + log), as finishHarnessLoginLaunch's detached worker is: a teardown bug must not take the
// daemon down.
func (s *Server) supersedeOneLoginRun(ctx context.Context, run types.AgentRun, actor string, newRunID uuid.UUID) {
	// WHO is attributed on the eventual run.kill row: the server, not the
	// person. They asked for a new sign-in, not for a kill — `superseded_for`
	// names whose sandbox it was, `superseded_by_run` the sign-in that replaced
	// it, so the row answers both "why did my box disappear" and "which one
	// took over" without a join back through harness.login.start.
	extra := map[string]any{
		"reason":            supersedeReasonNewLogin,
		"superseded_for":    actor,
		"superseded_by_run": newRunID.String(),
	}
	for attempt := 0; attempt < supersedeCASAttempts; attempt++ {
		// claimKillTransition takes ctx as given (its own doc comment), so THIS
		// call site owns the detach+bound: the launch POST's own context, which
		// must not let a closed tab cancel a CAS already in flight.
		claimCtx, claimCancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
		applied, err := s.claimKillTransition(claimCtx, run)
		claimCancel()
		if err != nil {
			// Tried again from a fresh read: the claim's wait for the run's start fence can spend claimCtx.
			slog.WarnContext(ctx, "wardynd: could not supersede a live sign-in sandbox",
				slog.String("run_id", run.ID.String()), slog.Any("error", err))
		}
		if applied {
			detached := context.WithoutCancel(ctx)
			run := run
			s.goBackground(func() {
				defer func() {
					if rec := recover(); rec != nil {
						slog.ErrorContext(detached, "wardynd: superseded sign-in teardown panicked",
							slog.String("run_id", run.ID.String()), slog.Any("panic", rec))
					}
				}()
				// killTeardownTail also takes ctx as given, so THIS goroutine — the
				// one place this cascade half runs — owns its own killCascadeTimeout
				// bound, same as claimKillTransition's above.
				tailCtx, tailCancel := context.WithTimeout(detached, killCascadeTimeout)
				defer tailCancel()
				killData := s.killTeardownTail(tailCtx, run, types.ActorSystem, "wardynd", extra, false)
				if len(killData) > 0 {
					// The state is KILLED and the row already carries the failing step;
					// the new sign-in PROCEEDS — the upload belt is what makes that safe.
					slog.WarnContext(detached, "wardynd: superseded sign-in sandbox was not fully torn down",
						slog.String("run_id", run.ID.String()), slog.Any("errors", killData))
				}
			})
			return
		}
		// Lost the CAS to a forward transition, or the claim failed. Re-read and try
		// from the state it actually holds; if it ended on its own there is nothing left to do.
		got, gerr := s.cfg.Store.GetRun(ctx, run.ID)
		if gerr != nil || isTerminalRunState(got.State) {
			return
		}
		run = got
	}
	// Out of attempts: the run kept winning forward transitions. Say so — the
	// caller's retry can still meet "too many runs at once" from this very run,
	// and a quota refusal with nothing in the log is unanswerable.
	slog.WarnContext(ctx, "wardynd: gave up superseding a live sign-in sandbox after repeated state changes",
		slog.String("run_id", run.ID.String()), slog.Int("attempts", supersedeCASAttempts))
}

// supersedeOlderLoginRuns is the SECOND pass, run immediately after the new run's row exists; it makes "one live sign-in
// per person" hold under CONCURRENCY in all but one named interleaving. Best effort, like the first pass: the capture
// PUT's KILLED guard is the belt, and nobody is locked out of signing in.
// The first pass reads the live runs and only THEN is the new row inserted, so two launches in flight for one person each
// read the other as not-yet-existing. A mutex would not fix it (wardynd runs replicated), so the tie-break is
// DETERMINISTIC: a launch supersedes only the caller's own login runs that come BEFORE its own in loginRunPrecedes' order.
//   - two live is unlikely, NOT IMPOSSIBLE: created_at is stamped IN-PROCESS before the insert, so timestamp order and
//     INSERT order can disagree (a second replica's clock, or a stall before CreateRun), and a pass then sees a sibling that
//     does not PRECEDE it. Neither is KILLED, so the capture PUT's guard does not apply. A third sign-in clears it, and
//     lockLoginSupersede closes it for launches that take it; where a store cannot lock, a LOW residual remains.
//   - NEVER ZERO: the LAST insert is followed only by its own pass, which never takes itself, so a survivor always exists.
//     A launch whose OWN run was already superseded must not supersede a live sibling, hence the live-set check below.
func (s *Server) supersedeOlderLoginRuns(ctx context.Context, actor, agent string, newRun types.AgentRun) {
	if s.cfg.Store == nil || actor == "" {
		return
	}
	live, err := s.liveLoginRunsBy(ctx, actor, agent)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not re-check this person's live sign-in sandboxes after the new one was created",
			slog.String("agent", agent), slog.Any("error", err))
		return
	}
	stillLive := false
	for _, run := range live {
		if run.ID == newRun.ID {
			stillLive = true
			break
		}
	}
	if !stillLive {
		// This launch's own run is already terminal — a sibling launch superseded
		// it. A dead run must not supersede a live one, or two launches end with
		// nothing signed in.
		return
	}
	for _, run := range live {
		if !loginRunPrecedes(run, newRun) {
			continue
		}
		s.supersedeOneLoginRun(ctx, run, actor, newRun.ID)
	}
}

// loginRunPrecedes is the total order above: created_at, then the run id as the
// tie-break for two rows stamped on the same clock reading. Total and
// replica-independent — both fields are stored on the row, so every caller
// orders the same pair the same way — and it answers false for a run against
// itself, which is what keeps a launch from superseding the run it just made.
func loginRunPrecedes(a, b types.AgentRun) bool {
	if a.CreatedAt.Equal(b.CreatedAt) {
		return a.ID.String() < b.ID.String()
	}
	return a.CreatedAt.Before(b.CreatedAt)
}

// liveLoginRunsBy answers "which of this person's login sandboxes are still live", through the optional store seam.
//
// The seam, not the core Store interface: widening Store would make every test double and embedding implement a query none
// is about (the RunsByCreatorPager rule). A store WITHOUT it is simply not superseded, with no unbounded-ListRuns fallback:
// this runs on a route half the package's doubles drive, and scanning a whole run table for at most one row is the cost
// ActiveRunsAtWorkspacePath was written to stop paying. The capture PUT's KILLED guard is the belt either way.
//
// Selected by creator + task + agent: `provider` is not a column on a run (it lives only in the harness.login.start audit
// datum), and the agent is what separates the AWS SSO login box from the subscription one.
func (s *Server) liveLoginRunsBy(ctx context.Context, actor, agent string) ([]types.AgentRun, error) {
	reader, ok := s.cfg.Store.(store.ActiveRunsByCreatorReader)
	if !ok {
		return nil, nil
	}
	return reader.ActiveRunsByCreator(ctx, actor, harnessLoginTask, agent)
}
