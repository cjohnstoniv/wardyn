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

// insertRefusals are the run insert's sentinel refusals. Each is answered before anything commits, so a launcher
// that meets one knows no row was stored (insertRefusedBeforeCommit).
var insertRefusals = []error{
	errOrgRevoked,                   // createRun's revoked-laptop gate, before the store
	store.ErrRunCapReached,          // the deployment's cap, counted in the insert's transaction
	store.ErrRunnerAtCapacity,       // the runner's limits, under its row lock in the insert's transaction
	store.ErrRunnerDraining,         // the runner's drain, read under its row lock in the insert's transaction
	store.ErrRunnerPoolStale,        // the pool fence, a check constraint on the insert
	store.ErrPortalRevoked,          // the portal fence, a check constraint on the insert
	store.ErrRunCreateKeySuperseded, // the Idempotency-Key bind, in the insert's transaction
	store.ErrRunQueueFull,           // the queue insert's count of the owner's waiting runs, in its transaction
	store.ErrRunInputUnavailable,    // a named run input, bound in the insert's transaction
	store.ErrRunParentEnded,         // a child run's parent or ancestor ended, read under lock in the insert's transaction
	store.ErrRunChildDepth,          // a child run's lineage check on the insert
	store.ErrScheduleBookingStale,   // a booking's schedule, read under its row lock in the queue insert's transaction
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

// settleRefusedInsert settles the PENDING run runID, whose identity was minted before its insert answered err. A
// row the insert stored, its commit landed with the reply lost, is failed from PENDING with its revoke cascade,
// which frees the slot it holds; the compare-and-set is the read back. With no row, a refusal before the commit,
// or a compare-and-set that failed, the identity is revoked as before. A commit that lands after the
// compare-and-set leaves the run to finalizeUndispatchedRuns.
func (s *Server) settleRefusedInsert(ctx context.Context, runID uuid.UUID, err error, hint string) {
	ctx = context.WithoutCancel(ctx)
	if !insertRefusedBeforeCommit(err) && s.failAndRevoke(ctx, runID, types.RunPending, hint) {
		slog.WarnContext(ctx, "wardynd: a run insert answered an error but its row was stored; the run is failed",
			slog.String("run_id", runID.String()), slog.Any("insert_err", err))
		return
	}
	s.cfg.Identity.RevokeRun(ctx, runID) //nolint:errcheck // best-effort cleanup of the minted-but-unused token
}

// settleRefusedQueuedInsert ends the QUEUED run runID when its queue insert answered err after storing it, so a
// create answered with an error leaves no run waiting, or starting, behind it. The row is read back first: a
// refusal before the commit, or no row, leaves nothing to end. A found row, or a read that failed, is ended by
// abortQueuedRun, which also kills a run a promoter took first.
func (s *Server) settleRefusedQueuedInsert(ctx context.Context, runID uuid.UUID, err error) {
	if insertRefusedBeforeCommit(err) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	_, gerr := s.cfg.Store.GetRun(ctx, runID)
	if errors.Is(gerr, store.ErrNotFound) {
		return
	}
	slog.WarnContext(ctx, "wardynd: a queued run's insert answered an error; a row it stored is ended",
		slog.String("run_id", runID.String()), slog.Any("insert_err", err), slog.Any("read_err", gerr))
	s.abortQueuedRun(ctx, runID, createRunInternalError)
}
