// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RunnerDrainStore keeps administrators' drains of registered runners (the runner_drains table).
type RunnerDrainStore interface {
	// DrainRunner sets runnerID's drain. set is false when it was already drained; the stored drain is
	// returned unchanged then.
	DrainRunner(ctx context.Context, runnerID uuid.UUID, d types.RunnerDrain) (stored types.RunnerDrain, set bool, err error)
	// UndrainRunner deletes the drain and returns it; cleared is false when there was none.
	UndrainRunner(ctx context.Context, runnerID uuid.UUID) (was types.RunnerDrain, cleared bool, err error)
	// RunnerDrains is the drains of ids, keyed by runner; a runner with none is absent.
	RunnerDrains(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.RunnerDrain, error)
}

var _ RunnerDrainStore = PG{}

// ErrRunnerDraining is a new sandbox refused on a runner an administrator drained: the drain was read under the
// runner's row lock, in the transaction that would have reserved the runner (lockRunnerRooms).
var ErrRunnerDraining = errors.New("store: the runner is drained")

// DrainRunner drains a claimed runner. ErrNotFound: the runner is not claimed (or not there). It first takes the
// runner's row FOR NO KEY UPDATE, the lock every reservation of a new sandbox on the runner holds while it reads
// the drain (lockRunnerRooms), so the two never interleave: a reservation that committed first is in the
// runner's In use once DrainRunner returns, and one that locks after it reads the drain and is refused.
func (s PG) DrainRunner(ctx context.Context, runnerID uuid.UUID, d types.RunnerDrain) (types.RunnerDrain, bool, error) {
	var stored types.RunnerDrain
	var set bool
	err := s.inTx(ctx, func(q Querier) error {
		set = false
		if _, err := q.Exec(ctx, `SELECT 1 FROM runners WHERE id = $1 FOR NO KEY UPDATE`, runnerID); err != nil {
			return fmt.Errorf("lock runner: %w", err)
		}
		err := q.QueryRow(ctx, `INSERT INTO runner_drains (runner_id, created_by, created_at, reason)
SELECT $1, $2, $3, $4 FROM runners WHERE id = $1 AND state = 'claimed'
ON CONFLICT (runner_id) DO NOTHING RETURNING created_by, created_at, reason`,
			runnerID, d.CreatedBy, d.CreatedAt, d.Reason).Scan(&stored.CreatedBy, &stored.CreatedAt, &stored.Reason)
		if err == nil {
			set = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("drain runner: %w", err)
		}
		err = q.QueryRow(ctx, `SELECT created_by, created_at, reason FROM runner_drains WHERE runner_id = $1`,
			runnerID).Scan(&stored.CreatedBy, &stored.CreatedAt, &stored.Reason)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("read runner drain: %w", err)
		}
		return nil
	})
	if err != nil {
		return types.RunnerDrain{}, false, err
	}
	return stored, set, nil
}

// lockedDrains is which of runners are drained, read in q after their rows were locked FOR NO KEY UPDATE: under
// READ COMMITTED the read sees every drain that committed before the locks were granted (DrainRunner).
func lockedDrains(ctx context.Context, q Querier, runners []uuid.UUID) (map[string]bool, error) {
	ids, err := collect(ctx, q, "read", "locked runner drains", `SELECT runner_id::text FROM runner_drains WHERE runner_id = ANY($1)`,
		[]any{runners}, func(row pgx.Row) (string, error) {
			var id string
			return id, row.Scan(&id)
		})
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// admitNewOnRunner is admitOnRunner for a run that takes a new sandbox on the runner (a create): a drained runner
// refuses it with ErrRunnerDraining, read under the same lock. q must be a pgx.Tx.
func admitNewOnRunner(ctx context.Context, q Querier, key string, need types.RunnerAmounts) error {
	rooms, err := lockRunnerRooms(ctx, q, []string{key}, uuid.Nil)
	if err != nil {
		return err
	}
	room, ok := rooms[key]
	switch {
	case !ok:
		return nil // left to the caller's own checks, as admitOnRunner does
	case room.drained:
		return ErrRunnerDraining
	case !room.fits(need):
		return room.refusal(need)
	}
	return nil
}

// UndrainRunner deletes runnerID's drain.
func (s PG) UndrainRunner(ctx context.Context, runnerID uuid.UUID) (types.RunnerDrain, bool, error) {
	var was types.RunnerDrain
	err := s.Pool.QueryRow(ctx, `DELETE FROM runner_drains WHERE runner_id = $1 RETURNING created_by, created_at, reason`,
		runnerID).Scan(&was.CreatedBy, &was.CreatedAt, &was.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.RunnerDrain{}, false, nil
	}
	if err != nil {
		return types.RunnerDrain{}, false, fmt.Errorf("undrain runner: %w", err)
	}
	return was, true, nil
}

// RunnerDrains is the drains of ids, without a lock; a runner with none is absent.
func (s PG) RunnerDrains(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.RunnerDrain, error) {
	rows, err := s.Pool.Query(ctx, `SELECT runner_id, created_by, created_at, reason FROM runner_drains WHERE runner_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("list runner drains: %w", err)
	}
	defer rows.Close()
	out := make(map[uuid.UUID]types.RunnerDrain, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var d types.RunnerDrain
		if err := rows.Scan(&id, &d.CreatedBy, &d.CreatedAt, &d.Reason); err != nil {
			return nil, fmt.Errorf("scan runner drain: %w", err)
		}
		out[id] = d
	}
	return out, rows.Err()
}
