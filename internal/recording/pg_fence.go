// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
)

// ErrRunLockDatabase is wrapped, beside ErrRunLock, in the error of a PGStore lock step whose transaction did not begin
// (no connection, or none before the context ended), or whose lock statement returned an error before the context
// ended. A lock step's error without it is a lock statement that had not returned when the context ended: most often
// a wait for a lock another save holds, though a database that stopped answering mid-statement reads the same. It
// names the step only; an error after the lock, in the write or the commit, carries neither.
var ErrRunLockDatabase = errors.New("the transaction for the lock did not begin, or the lock statement failed")

func (s *PGStore) runTx(ctx context.Context, key string, erase bool, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("%w: %w: %w", ErrRunLock, ErrRunLockDatabase, err)
	}
	defer db.Rollback(ctx, tx) // no-op after commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, db.RecordingLockClass, castRun(key)); err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("%w: %w: %w", ErrRunLock, ErrRunLockDatabase, err)
		}
		return fmt.Errorf("%w: the lock statement had not returned when the context ended: %w", ErrRunLock, err)
	}
	if !erase {
		var erased bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recording_erasures WHERE run_id = ANY($1::text[]))`, fenceKeys(key)).Scan(&erased); err != nil {
			return err
		}
		if erased {
			return ErrErased
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// FenceRun — see RunFence. It checks no erasure fence: a start opens the run's cast whether or not its recordings were
// erased.
func (s *PGStore) FenceRun(ctx context.Context, runID string, fn func(pgx.Tx) error) error {
	return s.runTx(ctx, runID, true, fn)
}
