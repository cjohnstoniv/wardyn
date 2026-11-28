// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
)

// runRetentionSweepInterval is how often the leader deletes expired run history.
const runRetentionSweepInterval = time.Hour

// runRetentionBatch and runRetentionMaxBatches bound one tick: at most 10,000 runs an hour, in statements of 500,
// so a window first set on a large install drains over hours instead of holding locks for one long delete.
const (
	runRetentionBatch      = 500
	runRetentionMaxBatches = 20
)

// minRunHistoryRetentionDays is the shortest window accepted. A shorter one would delete the history a
// member's recent runs and a unit's monthly usage report read; 0 (keep forever) is always accepted.
const minRunHistoryRetentionDays = 30

// validateRunHistoryRetentionDays refuses a negative WARDYN_RUN_HISTORY_RETENTION_DAYS, one from 1 to 29,
// and one above maxRetentionDays.
func validateRunHistoryRetentionDays(n int) error {
	if n < 0 || (n > 0 && n < minRunHistoryRetentionDays) || n > maxRetentionDays {
		return fmt.Errorf("WARDYN_RUN_HISTORY_RETENTION_DAYS is %d; it must be 0 (keep run history forever) or from %d to %d days", n, minRunHistoryRetentionDays, maxRetentionDays)
	}
	return nil
}

// runRetentionStore is what the sweep needs from the store.
type runRetentionStore interface {
	DeleteExpiredRuns(ctx context.Context, olderThan time.Duration, limit int) (int, error)
	RecordRunRetentionReceipt(ctx context.Context) (int, error)
}

// startRunRetention starts the leader's run-history retention sweep when days is above 0. Unset keeps every
// run forever: a run's row is the record its approvals, usage and audit trail hang from, so deleting one is
// the operator's decision, not a default. With days at 0 it still starts a receipt-only worker for the leader term,
// which never deletes: a count owed from a sweep that ran before the window was turned off, or from the previous
// leader's last batch, still gets its audit row.
func startRunRetention(rootCtx context.Context, leader *db.SweeperLeader, rs runRetentionStore, days int, ticks *sweephealth.Tracker) {
	if days <= 0 {
		leaderGo(rootCtx, leader, "run.retention", func(ctx context.Context) {
			runRetentionReceiptOnly(ctx, rs, runRetentionSweepInterval)
		})
		return
	}
	after := time.Duration(days) * 24 * time.Hour
	leaderGo(rootCtx, leader, "run.retention", func(ctx context.Context) {
		ticker := time.NewTicker(runRetentionSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = ticks.Tick(ctx, sweephealth.RunRetention, func(ctx context.Context) error {
					return runRetentionSweepTick(ctx, rs, after)
				})
			}
		}
	})
	slog.Info("wardynd: run history retention sweeper started", slog.Duration("after", after))
}

// runRetentionReceiptOnly writes the audit row owed for earlier deletions while the window is off: it asks at once
// and then every `every` until the leader term ends, a failure retried at the next poll. It does not stop after
// one answer: a batch of the previous leader that was still running at the handover can commit its delete and its
// count after this worker's first drain, and a later poll finds it. It never deletes.
func runRetentionReceiptOnly(ctx context.Context, rs runRetentionStore, every time.Duration) {
	for {
		_, _ = recordRunRetentionReceipt(ctx, rs)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// recordRunRetentionReceipt has the store write the audit row owed for earlier deletions, on a context that
// outlives the leader term, and logs what happened.
func recordRunRetentionReceipt(ctx context.Context, rs runRetentionStore) (int, error) {
	rctx := context.WithoutCancel(ctx)
	owed, err := rs.RecordRunRetentionReceipt(rctx)
	if err != nil {
		slog.ErrorContext(rctx, "wardynd: run history retention audit row not written; the next sweep tries again", slog.Any("err", err))
	} else if owed > 0 {
		slog.InfoContext(rctx, "wardynd: run history retention sweep deleted expired runs", slog.Int("deleted", owed))
	}
	return owed, err
}

// runRetentionSweepTick first writes the audit row owed for an earlier tick's deletions and, only if that
// succeeded, deletes expired runs in batches and writes the row for them, so the disappearance of run history is
// itself evidence. The count is kept in the database with each batch, and the row and the cursor that retires it
// commit together (store.RecordRunRetentionReceipt), so an interrupted or failed receipt is owed again and written
// once, with the window of the tick that owed it: a failed receipt skips this tick's deletes, so the next tick
// pays it before it deletes anything under its own window. A tick with nothing deleted and nothing owed writes no
// row.
func runRetentionSweepTick(ctx context.Context, rs runRetentionStore, after time.Duration) error {
	if _, err := recordRunRetentionReceipt(ctx, rs); err != nil {
		return err
	}
	// The batches and the closing receipt are this tick's: a closing receipt that runs after a successor leader's
	// tick has begun finds that tick's count, not this one's, and leaves it. The opening receipt names no tick, since
	// it pays whatever an earlier tick left.
	ctx = store.WithRunRetentionTick(ctx, uuid.New())
	var err error
	for i := 0; i < runRetentionMaxBatches; i++ {
		var n int
		n, err = rs.DeleteExpiredRuns(ctx, after, runRetentionBatch)
		if err != nil || n < runRetentionBatch {
			break
		}
	}
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: run history retention sweep error", slog.Any("err", err))
	}
	// The runs are already gone: the row is written even when the leader term ended during the tick.
	_, rerr := recordRunRetentionReceipt(ctx, rs)
	return errors.Join(err, rerr)
}
