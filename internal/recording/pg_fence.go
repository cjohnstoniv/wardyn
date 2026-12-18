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

// ErrRunLockDatabase is wrapped, beside ErrRunLock, in the error of a PGStore lock step that the database failed: it
// gave no transaction to take the lock in (no connection, or none before the context ended), or it failed the lock
// statement while the context still stood. A lock step's error without it is a wait for the run's lock that the
// context ended: the database had begun the transaction, so the lock is what it waited on.
var ErrRunLockDatabase = errors.New("the database failed or did not answer")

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
		return fmt.Errorf("%w: waiting for the run's lock: %w", ErrRunLock, err)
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
