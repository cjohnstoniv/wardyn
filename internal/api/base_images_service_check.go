// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Vars, not consts, only so tests can shorten them.
var (
	// servicePrewrappedLivePoll is how often a service registration's running check re-tests that it may go on, and
	// renews its work row's heartbeat.
	servicePrewrappedLivePoll = 15 * time.Second
	// servicePrewrappedLiveRead bounds one liveness test (the store read and the session read together). A test that
	// outlives it stops the check, as a false answer does.
	servicePrewrappedLiveRead = 5 * time.Second
	// servicePrewrappedStartBy is how young the work row must be, on the database clock, for the worker to start the
	// checker at all. With servicePrewrappedCheckBound it bounds when the checker can issue a create.
	servicePrewrappedStartBy = time.Minute
	// servicePrewrappedCheckBound bounds the checker call on this server's own clock, whatever the database says.
	servicePrewrappedCheckBound = store.PrewrappedCheckWindow
	// servicePrewrappedCreateFence is how long after the checker could last have issued a create the attempt's slot is
	// held and its NetworkPolicy kept: twice the Kubernetes API server's default request timeout (60 s). It is a bound,
	// not a proof: a timed-out request can keep running inside the API server, so a late create can still land after it
	// (the docs say so).
	servicePrewrappedCreateFence = 2 * time.Minute
	// servicePrewrappedFenceAge is the work row's age after which a reaper may reap and release an attempt no server is
	// renewing: no create of its checker can still be pending, under the fence's assumption.
	servicePrewrappedFenceAge = servicePrewrappedStartBy + servicePrewrappedCheckBound + servicePrewrappedCreateFence
	// servicePrewrappedReapBound bounds one containment or reap call.
	servicePrewrappedReapBound = time.Minute
	// servicePrewrappedWorkStale is how old a work row's heartbeat must be before any server acts on the attempt.
	servicePrewrappedWorkStale = 2 * time.Minute
	// servicePrewrappedReapEvery spaces the reaper's passes after the one at boot.
	servicePrewrappedReapEvery = time.Minute
	// servicePrewrappedBeforeInvoke runs between the start fence and the checker call: tests set it to put a pause there.
	// Nil in production.
	servicePrewrappedBeforeInvoke func()
)

// servicePrewrappedReapBatch is how many stale work rows one reaper pass claims.
const servicePrewrappedReapBatch = 16

// servicePrewrappedWork is what a service registration's check carries past its request.
type servicePrewrappedWork struct {
	check     store.ServiceImageCheck // id, attempt, namespace, and the authority it was admitted under
	image     string
	sponsor   string
	issue     oidc.Issue // admittedIssue(r.Context(), principal, s.cfg.Now()) at the request
	actorType types.ActorType
	principal string
}

// servicePrewrappedRun is the state a worker and its watch share for one attempt.
type servicePrewrappedRun struct {
	stopped  atomic.Bool // a liveness test said no, or the server is shutting down
	invoked  atomic.Bool // the checker call was made
	returned atomic.Bool // the checker call returned
}

// servicePrewrappedBeforeDeadline: at was strictly before the checker's deadline, and the context does not already
// report an end. Either test alone can miss: Err lags the deadline instant, and the instant misses a cancel.
func servicePrewrappedBeforeDeadline(at, deadline time.Time, err error) bool {
	return err == nil && at.Before(deadline)
}

// startServicePrewrappedCheck runs b's attempt in the background. It is called only after the registration's
// transaction committed, so the work row and the audit row already exist.
func (s *Server) startServicePrewrappedCheck(r *http.Request, c runner.FencedPrewrappedImageChecker, b types.BaseImageEntry, authority store.ServicePrewrappedAuthority, ns string) {
	_, sponsor, _ := serviceIdentityFromContext(r.Context())
	principal := principalFromRequest(r)
	w := servicePrewrappedWork{
		check:     store.ServiceImageCheck{ID: b.ID, Attempt: b.Check.Attempt, Namespace: ns, ServicePrewrappedAuthority: authority},
		image:     b.Image,
		sponsor:   sponsor,
		issue:     admittedIssue(r.Context(), principal, s.cfg.Now()),
		actorType: actorTypeFromRequest(r),
		principal: principal,
	}
	ctx := s.cfg.BaseCtx
	if ctx == nil {
		ctx = context.WithoutCancel(r.Context())
	}
	ctx = audit.WithSponsor(ctx, sponsor)
	s.goBackground(func() { s.runServicePrewrappedCheck(ctx, c, w) })
}

// servicePrewrappedLive reports whether the check may go on, failing closed: it is true only when the store says the
// attempt and the identity's authority still hold (which also renews the work row's heartbeat) and the sponsor's
// session is live, all within servicePrewrappedLiveRead. A false answer is logged with the read that decided it.
func (s *Server) servicePrewrappedLive(ctx context.Context, w servicePrewrappedWork, startBy time.Duration) bool {
	cause := s.servicePrewrappedStopCause(ctx, w, startBy)
	if cause == "" {
		return true
	}
	slog.InfoContext(ctx, "wardynd: service image check stopped",
		slog.String("base_image", w.check.ID.String()), slog.String("attempt", w.check.Attempt.String()), slog.String("cause", cause))
	return false
}

// servicePrewrappedStopCause is "" when the check may go on, else revoked, store_unreadable, session_unreadable or timeout.
func (s *Server) servicePrewrappedStopCause(ctx context.Context, w servicePrewrappedWork, startBy time.Duration) string {
	ps, ok := s.cfg.Store.(store.ServicePrewrappedStore)
	if !ok {
		return "store_unreadable"
	}
	rctx, cancel := context.WithTimeout(ctx, servicePrewrappedLiveRead)
	defer cancel()
	unreadable := func(cause string) string {
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			return "timeout"
		}
		return cause
	}
	// A read that came back after the absolute deadline, or after the context ended, is stale whatever it says:
	// a client that ignores its context may answer late, and only an answer inside the bound counts as live.
	expired := func() bool {
		d, _ := rctx.Deadline()
		return !servicePrewrappedBeforeDeadline(time.Now(), d, rctx.Err())
	}
	live, err := ps.ServiceImageCheckLive(rctx, w.check, startBy)
	if err != nil {
		return unreadable("store_unreadable")
	}
	if !live {
		return "revoked"
	}
	if expired() {
		return "timeout"
	}
	if s.cfg.SessionRevocations == nil {
		return "session_unreadable"
	}
	status, err := oidc.CheckSession(rctx, s.cfg.SessionRevocations, w.sponsor, "", w.issue, -1)
	if err != nil {
		return unreadable("session_unreadable")
	}
	if status != oidc.SessionLive {
		return "revoked"
	}
	if expired() {
		return "timeout"
	}
	return ""
}

// servicePrewrappedRenew renews the work row's heartbeat alone, whatever the answer. A failed renewal logs and changes nothing else.
func (s *Server) servicePrewrappedRenew(ctx context.Context, w servicePrewrappedWork) {
	ps, ok := s.cfg.Store.(store.ServicePrewrappedStore)
	if !ok {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), servicePrewrappedLiveRead)
	defer cancel()
	if _, err := ps.ServiceImageCheckLive(rctx, w.check, 0); err != nil {
		slog.WarnContext(ctx, "wardynd: service image check heartbeat not renewed",
			slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
	}
}

// servicePrewrappedContain asks for the attempt's pods in its recorded namespace to go. The NetworkPolicy stays.
func (s *Server) servicePrewrappedContain(ctx context.Context, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), servicePrewrappedReapBound)
	defer cancel()
	if err := c.ContainPrewrappedImageCheck(rctx, w.check.Attempt, w.check.Namespace); err != nil {
		slog.WarnContext(ctx, "wardynd: service image check not yet contained; the next tick tries again",
			slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
	}
}

// servicePrewrappedTick is one beat of the watch: the heartbeat first, in every state, then the stop decision and
// containment while the checker call is unresolved.
func (s *Server) servicePrewrappedTick(ctx context.Context, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork, st *servicePrewrappedRun, deadline time.Time) {
	contained := false
	if ctx.Err() != nil && !st.returned.Load() && !st.stopped.Swap(true) {
		s.servicePrewrappedContain(ctx, c, w) // shutdown: one containment, then ticks go on until the call returns
		contained = true
	}
	if st.stopped.Load() || st.returned.Load() {
		s.servicePrewrappedRenew(ctx, w)
	} else if !s.servicePrewrappedLive(ctx, w, 0) {
		st.stopped.Store(true)
	}
	unresolved := st.invoked.Load() && !st.returned.Load()
	if unresolved && !contained && (st.stopped.Load() || !time.Now().Before(deadline)) {
		s.servicePrewrappedContain(ctx, c, w)
	}
}

// watchServicePrewrapped ticks every servicePrewrappedLivePoll until the returned stop function is called.
func (s *Server) watchServicePrewrapped(ctx context.Context, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork, st *servicePrewrappedRun, deadline time.Time) (stop func()) {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		tick := time.NewTicker(servicePrewrappedLivePoll)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				s.servicePrewrappedTick(ctx, c, w, st, deadline)
			}
		}
	}()
	return func() { close(done); <-finished }
}

// runServicePrewrappedCheck is one service registration's check: the start fence, a watch that stops it, the checker
// under its one deadline, a publication fenced by the identity's authority, and, after the creation fence, the reap and
// the release of the work row. See the docs for what each step proves.
func (s *Server) runServicePrewrappedCheck(ctx context.Context, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork) {
	ctx = audit.WithSponsor(ctx, w.sponsor)
	// The deadline is fixed before the start fence's first database read and is the only context the checker gets.
	// Nothing cancels it before this function returns.
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), servicePrewrappedCheckBound)
	defer ccancel()
	deadline, _ := cctx.Deadline()

	var called bool
	var returnedAt time.Time
	if c.PrewrappedCheckNamespace() == w.check.Namespace && s.servicePrewrappedLive(ctx, w, servicePrewrappedStartBy) {
		st := &servicePrewrappedRun{}
		stopWatch := s.watchServicePrewrapped(ctx, c, w, st, deadline)
		defer stopWatch()
		if hook := servicePrewrappedBeforeInvoke; hook != nil {
			hook()
		}
		var verdicts []runner.ImageArchVerdict
		verdicts, called, returnedAt = s.servicePrewrappedInvoke(cctx, deadline, c, w, st)
		if called {
			s.servicePrewrappedPublish(ctx, w, st, verdicts)
		}
		s.servicePrewrappedFenceAndReap(ctx, c, w, called, returnedAt)
		return
	}
	s.servicePrewrappedFenceAndReap(ctx, c, w, false, returnedAt)
}

// servicePrewrappedInvoke makes the one checker call, unless the deadline passed or the check was stopped first.
func (s *Server) servicePrewrappedInvoke(cctx context.Context, deadline time.Time, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork, st *servicePrewrappedRun) ([]runner.ImageArchVerdict, bool, time.Time) {
	if !servicePrewrappedBeforeDeadline(time.Now(), deadline, cctx.Err()) {
		slog.InfoContext(cctx, "wardynd: service image check not started: its deadline passed", slog.String("attempt", w.check.Attempt.String()))
		return nil, false, time.Time{}
	}
	if st.stopped.Load() {
		slog.InfoContext(cctx, "wardynd: service image check not started: it was stopped", slog.String("attempt", w.check.Attempt.String()))
		return nil, false, time.Time{}
	}
	st.invoked.Store(true)
	verdicts := c.CheckPrewrappedImageKeepingPolicy(cctx, w.check.Attempt, w.image)
	returnedAt := time.Now()
	expired := !servicePrewrappedBeforeDeadline(returnedAt, deadline, cctx.Err())
	st.returned.Store(true)
	if expired {
		st.stopped.Store(true) // its verdict is not published, whatever it says
		slog.InfoContext(cctx, "wardynd: service image check bound passed; nothing published", slog.String("attempt", w.check.Attempt.String()))
	}
	return verdicts, true, returnedAt
}

// servicePrewrappedPublish publishes the verdict of a call that returned strictly before its deadline on a check
// that was not stopped: the final liveness test, then the verdict and its admit row in one transaction.
func (s *Server) servicePrewrappedPublish(ctx context.Context, w servicePrewrappedWork, st *servicePrewrappedRun, verdicts []runner.ImageArchVerdict) {
	if st.stopped.Load() {
		slog.InfoContext(ctx, "wardynd: service image check not published", slog.String("attempt", w.check.Attempt.String()))
		return
	}
	ps, ok := s.cfg.Store.(store.ServicePrewrappedStore)
	if !ok || !s.servicePrewrappedLive(ctx, w, 0) {
		return
	}
	status, reason, accepted := runner.AggregateImageCheck(verdicts)
	outcome := "success"
	if status != types.BaseImageCheckReady {
		outcome = "failure"
	}
	ev := s.auditEvent(nil, w.actorType, w.principal, "base_image.admit", w.check.ID.String(), outcome, mustJSON(map[string]any{
		"image": w.image, "status": status, "reason": reason, "accepted_arches": accepted, "attempt": w.check.Attempt.String()}))
	ev = s.stampAuditEvent(ctx, ev)
	ev.Data = audit.StampDryRun(ctx, ev.Data)
	if s.cfg.RunnerAuditPrepare == nil {
		slog.ErrorContext(ctx, "wardynd: service image check verdict not published: no audit preparation", slog.String("attempt", w.check.Attempt.String()))
		return
	}
	ev, err := s.cfg.RunnerAuditPrepare(ctx, ev)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: service image check verdict not published: its audit row could not be prepared",
			slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
		return
	}
	if _, err := ps.FinishServiceImageCheck(ctx, w.check, status, reason, accepted, &ev); err != nil {
		level := slog.LevelWarn
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrServiceIdentityInactive) || errors.Is(err, store.ErrNotFound) {
			level = slog.LevelInfo // superseded, ended or revoked: the row has moved on
		}
		slog.Log(ctx, level, "wardynd: service image check verdict not published",
			slog.String("base_image", w.check.ID.String()), slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
	}
}

// servicePrewrappedFenceAndReap waits out the creation fence when a checker call was made, then reaps the attempt in
// its recorded namespace and, only on a nil reap, releases its work row. It never releases without both.
func (s *Server) servicePrewrappedFenceAndReap(ctx context.Context, c runner.FencedPrewrappedImageChecker, w servicePrewrappedWork, called bool, returnedAt time.Time) {
	if called {
		timer := time.NewTimer(time.Until(returnedAt.Add(servicePrewrappedCreateFence)))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return // the work row stays: the reaper finishes it once the row is fenced
		}
	}
	ps, ok := s.cfg.Store.(store.ServicePrewrappedStore)
	if !ok {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), servicePrewrappedReapBound)
	defer cancel()
	if err := c.ReapPrewrappedImageCheck(rctx, w.check.Attempt, w.check.Namespace); err != nil {
		slog.WarnContext(ctx, "wardynd: service image check not yet reaped; another pass retries",
			slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
		return
	}
	if err := ps.ReleaseServiceImageCheckWork(rctx, w.check.Attempt); err != nil {
		slog.WarnContext(ctx, "wardynd: service image check not yet reaped; another pass retries",
			slog.String("attempt", w.check.Attempt.String()), slog.Any("err", err))
	}
}

// startServicePrewrappedReaper starts the loop that contains, and after the creation fence reaps and releases, the work
// of attempts no server is renewing: a pass now, then one every servicePrewrappedReapEvery, until the base context
// ends. With no base context, no work store or no fenced substrate it does nothing.
func (s *Server) startServicePrewrappedReaper() {
	base := s.watcherBaseCtx()
	ps, hasStore := s.cfg.Store.(store.ServicePrewrappedStore)
	c, fenced := s.cfg.Runner.(runner.FencedPrewrappedImageChecker)
	if base == nil || !hasStore || !fenced {
		return
	}
	s.goBackground(func() {
		s.servicePrewrappedReapPass(base, ps, c)
		tick := time.NewTicker(servicePrewrappedReapEvery)
		defer tick.Stop()
		for {
			select {
			case <-base.Done():
				return
			case <-tick.C:
				s.servicePrewrappedReapPass(base, ps, c)
			}
		}
	})
}

// servicePrewrappedReapPass claims the stale work rows and acts on each: a row not yet old enough is only contained,
// an old one is reaped and, on a nil reap, released.
func (s *Server) servicePrewrappedReapPass(ctx context.Context, ps store.ServicePrewrappedStore, c runner.FencedPrewrappedImageChecker) {
	rows, err := ps.ClaimStaleServiceImageCheckWork(ctx, servicePrewrappedWorkStale, servicePrewrappedFenceAge, servicePrewrappedReapBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "wardynd: service image check reaper could not read its work", slog.Any("err", err))
		}
		return
	}
	for _, row := range rows {
		rctx, cancel := context.WithTimeout(ctx, servicePrewrappedReapBound)
		s.servicePrewrappedReapRow(rctx, ps, c, row)
		cancel()
	}
}

func (s *Server) servicePrewrappedReapRow(ctx context.Context, ps store.ServicePrewrappedStore, c runner.FencedPrewrappedImageChecker, row store.StaleServiceImageCheck) {
	var err error
	if row.Fenced {
		err = c.ReapPrewrappedImageCheck(ctx, row.Attempt, row.Namespace)
	} else {
		err = c.ContainPrewrappedImageCheck(ctx, row.Attempt, row.Namespace)
	}
	if err == nil && row.Fenced {
		err = ps.ReleaseServiceImageCheckWork(ctx, row.Attempt)
		if err == nil {
			slog.InfoContext(ctx, "wardynd: service image check reaped",
				slog.String("attempt", row.Attempt.String()), slog.String("namespace", row.Namespace))
			return
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, runner.ErrPlacementNotServed):
		slog.WarnContext(ctx, "wardynd: service image check is in a namespace this server does not serve; its slot stays",
			slog.String("attempt", row.Attempt.String()), slog.String("namespace", row.Namespace))
	case errors.Is(err, runner.ErrNoPrewrappedReaper):
		slog.DebugContext(ctx, "wardynd: no substrate here reaps service image checks", slog.String("attempt", row.Attempt.String()))
	default:
		slog.WarnContext(ctx, "wardynd: service image check not yet cleaned up; another pass retries",
			slog.String("attempt", row.Attempt.String()), slog.String("namespace", row.Namespace), slog.Any("err", err))
	}
}
