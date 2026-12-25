// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The limit watch: a relayed request of a session no other watch holds (the run's owner, a run caller, a browser
// inbound session, a super admin, a service identity's sponsor) is asked the re-check's profile arm again every
// uiReassertInterval, so a governance limit set after the request began closes it, a WebSocket's back connection
// included (#3943). A sponsor's session is asked the sponsor arm too, and at once when a sponsorship ends. A definite
// refusal ends it at once; a profile or run read that fails is asked again and ends the stream only once nothing has
// answered for the site's session budget (session_budget.go). A helper's session keeps supportWatch, an issuer portal's its streamCut, and an inbound token's
// stream watchInboundStream.

// limitWatchCtx is the context a relayed request of a session with no grant runs under: ctx and a no-op for a request
// an inbound token admitted (watchInboundStream holds its stream), else a cancellable child that limitWatch cancels at
// the first definite refusal. stop ends the watch and must be called when the request is done.
func (s *Server) limitWatchCtx(ctx context.Context, sess uiSession) (context.Context, func()) {
	if _, token := ctx.Value(inboundReadmitCtxKey{}).(inboundReadmission); token {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	go s.limitWatch(ctx, cancel, sess, s.sponsorMoves.next())
	return ctx, cancel
}

// limitWatch asks limitWatchCheck every uiReassertInterval, and when a sponsorship ends (moved), until ctx ends. A
// definite refusal cancels ctx first, then writes the refusal's row. A check with no answer rides the site's session
// budget, as the desktop and token watches do: a brief failure recovers, and one that lasts the whole budget ends the relay with the budget's ended row.
func (s *Server) limitWatch(ctx context.Context, cancel context.CancelFunc, sess uiSession, moved <-chan struct{}) {
	tick := time.NewTicker(time.Duration(cmp.Or(supportWatchEveryNS.Load(), int64(uiReassertInterval))))
	defer tick.Stop()
	surface := sessionSurfaceUIApp
	if sess.Inbound {
		surface = sessionSurfaceInbound
	}
	b := s.newSessionBudget(ctx, uiWatchID(sess, surface))
	defer b.leave()
	for {
		select {
		case <-ctx.Done():
			return
		case <-moved:
			moved = s.sponsorMoves.next()
		case <-tickOrRetry(tick.C, b):
		}
		de, err := s.limitWatchCheck(ctx, sess)
		if ctx.Err() != nil {
			return // the stream ended on its own meanwhile
		}
		v := b.observe("authority", err)
		if !v.ends() {
			continue
		}
		cancel()
		if v == budgetSpent {
			b.end()
			return
		}
		if de == nil { // the run is gone: nothing to name
			return
		}
		actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), inboundReadmitTimeout)
		if sess.Inbound && de.reason != uiDeniedReasonNotAuthorized {
			s.auditInboundUnitDenies(actx, sess)
		} else {
			_ = s.uiDenyReassert(sess, de.reason, de.status, de.msg)
		}
		acancel()
		return
	}
}

// limitWatchCheck is one tick: the run read fresh, on a service identity's run whether a sponsor's session still
// has a sponsor behind it, and the profile arm the re-check asks, each bounded by
// supportWatchWait. A run that is gone (de nil) or a 403 from an arm (de the refusal) answers errRelayAuthorityEnded;
// a read that fails, any other answer from the arm or the bound running out answers an unconfirmed error, which
// rides the session budget.
func (s *Server) limitWatchCheck(ctx context.Context, sess uiSession) (de *uiDialError, err error) {
	ctx, stop := context.WithTimeout(ctx, time.Duration(cmp.Or(supportWatchWaitNS.Load(), int64(supportWatchWait))))
	defer stop()
	run, err := s.cfg.Store.GetRun(ctx, sess.Run)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errRelayAuthorityEnded
	case err != nil:
		return nil, unconfirmed(err)
	}
	if _, service := serviceOfRun(run); service && sess.Caller == "" {
		ok, err := s.sponsorEntry(ctx, run, sess.Principal, sess.Role == oidc.RoleAdmin, time.Unix(sess.AuthorizedAt, sess.AuthorizedNs).UTC())
		switch {
		case err != nil:
			return nil, unconfirmed(err)
		case !ok:
			return &uiDialError{status: http.StatusForbidden, reason: uiDeniedReasonNotAuthorized, msg: uiSessionNoLongerAuthorizedMsg}, errRelayAuthorityEnded
		}
	}
	switch de := s.uiSessionLimitDenial(ctx, sess, run); {
	case de == nil:
		return nil, nil
	case de.status == http.StatusForbidden:
		return de, errRelayAuthorityEnded
	default:
		return nil, unconfirmed(errRelayAuthorityEnded)
	}
}

// uiSessionLimitDenial is the profile arm uiSessionArms asks for sess, with no row: the inbound arm for an inbound
// session, the session arm for any other.
func (s *Server) uiSessionLimitDenial(ctx context.Context, sess uiSession, run types.AgentRun) *uiDialError {
	if sess.Inbound {
		return s.uiInboundUnitDenial(ctx, sess, run)
	}
	return s.uiSessionUnitDenial(ctx, sess, run)
}
