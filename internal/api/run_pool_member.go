// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errPoolMembershipUnavailable is runnerPoolMemberRefusal's error for a store that keeps no runner pools.
var errPoolMembershipUnavailable = errors.New("the run's pool membership cannot be read")

// runnerLeftPoolMsg answers a resume, revive or live edit of a run whose runner was removed from the pool the run
// was placed in. It says what is true of every operation that reaches the check, a paused run's resume, a lost run's
// revive and a live run's egress edit: the request was refused, and the same request goes through once the runner is
// a member again. What the run was doing is not said: a paused run stays paused, a lost run stays lost and a live one
// keeps running as it was.
func runnerLeftPoolMsg(pool string) string {
	return fmt.Sprintf("The runner this run is on is no longer a member of %s, so this request was refused. Add the runner back to the pool, then try again.", pool)
}

// runnerPoolMemberRefusal re-asserts, for a resume, a revive or the live egress edit that falls back to one, what placement asked of a run's pool: the runner the
// run was placed on, a person's or the organisation's (RunnerID) or a remote-hosted one (RunnerPoolExecutor), is
// still a member of the pool it was placed in. A pool is a label for a choice (types.AgentRun.RunnerPoolID), but a
// membership removed since is the owner's word that the runner no longer serves it. Membership is read the way the
// queue reads it for a kept runner (queuePoolMembers, poolHasRunner). A run on no pool, or on neither kind of runner
// (a run this control plane's own executor holds), is not asked; a membership that cannot be read, or a store that keeps
// no pools, is an error, which
// the caller answers as an unreadable check, so nothing is started or thawed.
func (s *Server) runnerPoolMemberRefusal(ctx context.Context, run types.AgentRun) (*ownerRefusal, error) {
	if run.RunnerPoolID == nil || run.RunnerID == nil && run.RunnerPoolExecutor == "" {
		return nil, nil
	}
	// A run bound to a pool and a runner needs the membership to be read, as dispatch's namespace read does
	// (orgRunnerNamespace): a store that keeps no pools cannot answer, which is not an answer of "a member".
	ps, ok := s.cfg.Store.(store.RunnerPoolStore)
	if !ok {
		return nil, errPoolMembershipUnavailable
	}
	members, err := queuePoolMembers(ctx, ps, *run.RunnerPoolID)
	if err != nil {
		return nil, fmt.Errorf("list the run's pool members: %w", err)
	}
	if run.RunnerID != nil && poolHasRunner(members, *run.RunnerID) ||
		run.RunnerID == nil && slices.ContainsFunc(members, func(m types.RunnerPoolMember) bool { return m.RemoteRunnerID == run.RunnerPoolExecutor }) {
		return nil, nil
	}
	// A pool that is deleted is answered as the neighbouring pool refusals answer it (ownerPoolRefusal): it is not
	// there to add the runner back to, so the message does not say to.
	pool, err := ps.GetRunnerPool(ctx, *run.RunnerPoolID)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && pool.State == types.RunnerPoolDeleted:
		return &ownerRefusal{status: runnerpool.ReasonNotFound.Status(), reason: string(runnerpool.ReasonNotFound), msg: runnerpool.NotFoundMsg()}, nil
	case err != nil:
		return nil, fmt.Errorf("read the run's pool: %w", err)
	}
	return &ownerRefusal{status: http.StatusConflict, reason: reasonRunnerLeftPool, msg: runnerLeftPoolMsg(pool.Name)}, nil
}

// stoppedResumePoolRefusal is the pool membership check of a Resume of a stopped pause that still owes an agent start,
// made under the run's lock before the Resume reconciles the stop, thaws anything or claims the run
// (claimStoppedResume): a refusal leaves the row exactly as it was. It answers as resumeRefusal does for a
// frozen pause: a run.resume denied row, one per pause, and a check that cannot be answered refuses with 503 and no
// row. The revive's own check (reviveOwnerRecheck) stays as the later guard.
func (s *Server) stoppedResumePoolRefusal(ctx context.Context, run types.AgentRun, actorType types.ActorType, principal string) error {
	// The run's lock is held and ctx may have no deadline: the whole membership decision, its pool read included, is
	// on one heldStoreCallBound, so a stalled read answers 503 and releases the lock as a frozen resume's does.
	rctx, cancel := context.WithTimeout(ctx, heldStoreCallBound)
	defer cancel()
	ref, err := s.runnerPoolMemberRefusal(rctx, run)
	if err != nil {
		return &errResumeRefused{&ownerRefusal{status: http.StatusServiceUnavailable, reason: reasonOwnerUnverifiable,
			msg: loggedMsg(rctx, "re-check the run's runner pool membership", err)}}
	}
	if ref == nil {
		return nil
	}
	if s.pause.firstDenial(run.ID, run.PausedAt) {
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.resume", run.ID.String(), "denied",
			mustJSON(map[string]any{"reason": "resume", "method": "stop", "paused_reason": run.PausedReason, "paused_at": run.PausedAt,
				"subject": run.CreatedBy, "refusal": ref.reason})))
	}
	return &errResumeRefused{ref}
}

// reviveClaimError is the refusal for a revive's claim that failed with err. The claim reads the run's pool
// membership again under the pool's lock (the same check as reviveOwnerRecheck's, for a removal that raced the
// revive) and tells three causes apart: a runner that left the pool (run_runner_left_pool), a pool that is deleted or
// gone (the pool refusals' runner_pool_not_found) and a membership that could not be read (owner_unverifiable, as
// the early check answers it). Any other failure is a claim that could not be made.
func (s *Server) reviveClaimError(ctx context.Context, run types.AgentRun, err error, actorType types.ActorType, actor string) *reviveError {
	var left *store.RunnerLeftPoolError
	denied := func(reason string) {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			mustJSON(map[string]any{"subject": run.CreatedBy, "reason": reason, "pool_id": run.RunnerPoolID})))
	}
	switch {
	case errors.As(err, &left):
		denied(reasonRunnerLeftPool)
		return reviveRefused(http.StatusConflict, reasonRunnerLeftPool, runnerLeftPoolMsg(left.Pool))
	case errors.Is(err, store.ErrRunnerPoolGone):
		denied(string(runnerpool.ReasonNotFound))
		return reviveRefused(runnerpool.ReasonNotFound.Status(), string(runnerpool.ReasonNotFound), runnerpool.NotFoundMsg())
	case errors.Is(err, store.ErrPoolMembershipUnreadable):
		return reviveRefused(http.StatusServiceUnavailable, reasonOwnerUnverifiable, loggedMsg(ctx, "re-check the run's runner pool membership", err))
	}
	return reviveRefused(http.StatusServiceUnavailable, reasonReviveClaimFailed, loggedMsg(ctx, "claim the run for revive", err))
}
