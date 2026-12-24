// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/lifecycle"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// insertRefusals are the run insert's sentinel refusals. Each is answered before anything commits, so a launcher
// that meets one knows no row was stored (insertRefusedBeforeCommit).
var insertRefusals = []error{
	errOrgRevoked,                   // createRun's revoked-laptop gate, before the store
	store.ErrRunCapReached,          // the deployment's cap, counted in the insert's transaction
	store.ErrRunnerAtCapacity,       // the runner's limits, under its row lock in the insert's transaction
	store.ErrRunnerDraining,         // the runner's drain, read under its row lock in the insert's transaction
	store.ErrRunnerPoolStale,        // the pool fence, a check constraint on the insert
	store.ErrPortalRevoked,          // the portal fence, a check constraint on the insert
	store.ErrRunUnitGone,            // the unit fence, the id's NOT NULL on the insert
	store.ErrRunCreateKeySuperseded, // the Idempotency-Key bind, in the insert's transaction
	store.ErrRunQueueFull,           // the queue insert's count of the owner's waiting runs, in its transaction
	store.ErrRunInputUnavailable,    // a named run input, bound in the insert's transaction
	store.ErrRunParentEnded,         // a child run's parent or ancestor ended, read under lock in the insert's transaction
	store.ErrRunChildDepth,          // a child run's lineage check on the insert
	store.ErrScheduleBookingStale,   // a booking's schedule, read under its row lock in the queue insert's transaction
	store.ErrWorkloadSuperseded,     // a workload's launch, recorded in the queue insert's transaction
	store.ErrWorkloadBindingGone,    // the namespace binding of that launch, locked in the same transaction
}

// insertRefusedBeforeCommit reports whether err is a run insert's refusal answered before anything commits: the
// person's run limit or one of insertRefusals. Any other error can come from a commit that landed with its reply
// lost, since the insert returns its commit's own error, so the launcher reads the run back.
func insertRefusedBeforeCommit(err error) bool {
	var lim *store.ConcurrentRunLimitError
	if errors.As(err, &lim) {
		return true
	}
	for _, refusal := range insertRefusals {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// detachedBounded is ctx without its cancellation, bounded by heldStoreCallBound: the context a launcher's failure
// writes run on, each under its own bound, so a store that stops answering cannot hold the launch past it.
func detachedBounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), heldStoreCallBound)
}

// unusedIdentityRevokeTries is how many more times a minted identity whose run was never stored is revoked after
// its first revoke failed, and unusedIdentityRevokeEvery the wait before each; variables only so a test can shorten
// them.
var (
	unusedIdentityRevokeTries = 5
	unusedIdentityRevokeEvery = revokeOwedTick
)

// queuedInsertLateWindow is how long readQueuedInsert keeps reading a store that cannot wait for an open insert, every
// queuedInsertLatePoll. Variables only so a test can shorten them.
var (
	queuedInsertLateWindow = 2 * time.Second
	queuedInsertLatePoll   = 200 * time.Millisecond
)

// queuedInsertReader is a store that reads a queued run after the pool's open insert has finished (PG.QueuedRunAfterInsert).
type queuedInsertReader interface {
	QueuedRunAfterInsert(ctx context.Context, poolID, id uuid.UUID) (types.AgentRun, error)
}

// settleRefusedInsert settles the PENDING run runID, whose identity was minted before its insert answered err. A
// row the insert stored, its commit landed with the reply lost, is failed from PENDING with its revoke cascade,
// which frees the slot it holds; the compare-and-set is the read back. With no row, a refusal before the commit,
// or a compare-and-set that failed, the identity is revoked as before. A commit that lands after the
// compare-and-set leaves the run to finalizeUndispatchedRuns. The fail and the revoke each run on their own
// detachedBounded context, so a store or provider that stops answering cannot hold the caller past two bounds.
func (s *Server) settleRefusedInsert(ctx context.Context, runID uuid.UUID, err error, hint string) {
	if !insertRefusedBeforeCommit(err) && s.failStoredInsert(ctx, runID, err, hint) {
		return
	}
	rctx, cancel := detachedBounded(ctx)
	defer cancel()
	s.revokeUnusedIdentity(rctx, runID)
}

// failStoredInsert fails the PENDING run runID, on its own bound, and reports whether the compare-and-set won.
func (s *Server) failStoredInsert(ctx context.Context, runID uuid.UUID, err error, hint string) bool {
	ctx, cancel := detachedBounded(ctx)
	defer cancel()
	if !s.failAndRevoke(ctx, runID, types.RunPending, hint) {
		return false
	}
	slog.WarnContext(ctx, "wardynd: a run insert answered an error but its row was stored; the run is failed",
		slog.String("run_id", runID.String()), slog.Any("insert_err", err))
	return true
}

// revokeUnusedIdentity revokes the identity minted for run runID, which has no row to carry an owed mark. A revoke
// that fails writes a run.revoke failure row naming the step, never the token, and is tried again in the
// background; the retry that lands writes the success row.
func (s *Server) revokeUnusedIdentity(ctx context.Context, runID uuid.UUID) {
	err := revokeStep(ctx, func(ctx context.Context) error { return s.cfg.Identity.RevokeRun(ctx, runID) })
	if err == nil {
		return
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.revoke", runID.String(), "failure",
		mustJSON(lifecycle.WithFailedSteps(map[string]any{"identity_error": auditStep(ctx, auditStepRevokeIdentity, err, slog.String("run_id", runID.String()))}))))
	base := s.cfg.BaseCtx
	if base == nil {
		return
	}
	s.goBackground(func() {
		for range unusedIdentityRevokeTries {
			select {
			case <-base.Done():
				return
			case <-time.After(unusedIdentityRevokeEvery):
			}
			if revokeStep(base, func(ctx context.Context) error { return s.cfg.Identity.RevokeRun(ctx, runID) }) == nil {
				s.recordAudit(base, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.revoke", runID.String(), "success",
					mustJSON(lifecycle.WithFailedSteps(map[string]any{}))))
				return
			}
		}
		slog.ErrorContext(base, "wardynd: a minted run identity could not be revoked after its run's insert answered an error",
			slog.String("run_id", runID.String()))
	})
}

// settleRefusedQueuedInsert ends the QUEUED run runID, bound to pool, when its queue insert answered err after storing
// it, so a create answered with an error leaves no run waiting, or starting, behind it. The row is read back first
// (readQueuedInsert): a refusal before the commit leaves nothing to end. A found row, or a read that failed, is ended by
// abortQueuedRunOn, which also kills a run a promoter took first. The read and the end each run on their own
// detachedBounded context.
func (s *Server) settleRefusedQueuedInsert(ctx context.Context, runID uuid.UUID, pool *uuid.UUID, err error) {
	if insertRefusedBeforeCommit(err) {
		return
	}
	rctx, cancelRead := detachedBounded(ctx)
	gerr := s.readQueuedInsert(rctx, runID, pool)
	cancelRead()
	if errors.Is(gerr, store.ErrNotFound) {
		return
	}
	slog.WarnContext(ctx, "wardynd: a queued run's insert answered an error; a row it stored is ended",
		slog.String("run_id", runID.String()), slog.Any("insert_err", err), slog.Any("read_err", gerr))
	s.abortQueuedRunOn(context.WithoutCancel(ctx), runID, createRunInternalError)
}

// readQueuedInsert reads run runID after the insert that may have stored it has finished: a store that can wait for the
// pool's open insert does (the insert holds the pool row until its commit), so the answer is final. Any other store is
// read until the run is found, the read fails, or queuedInsertLateWindow passes. store.ErrNotFound is a run not stored.
func (s *Server) readQueuedInsert(ctx context.Context, runID uuid.UUID, pool *uuid.UUID) error {
	if r, ok := s.cfg.Store.(queuedInsertReader); ok && pool != nil {
		_, err := r.QueuedRunAfterInsert(ctx, *pool, runID)
		return err
	}
	until := time.Now().Add(queuedInsertLateWindow)
	for {
		_, err := s.cfg.Store.GetRun(ctx, runID)
		if !errors.Is(err, store.ErrNotFound) || !time.Now().Add(queuedInsertLatePoll).Before(until) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(queuedInsertLatePoll):
		}
	}
}
