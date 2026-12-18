// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
)

// SweepTicks is the Postgres-backed sweephealth.Store: one sweep_ticks row per
// sweep, shared by every replica (migration 0120).
type SweepTicks struct{ pool *pgxpool.Pool }

// NewSweepTicks returns the shared tick record on pool.
func NewSweepTicks(pool *pgxpool.Pool) *SweepTicks { return &SweepTicks{pool: pool} }

var _ sweephealth.Store = (*SweepTicks)(nil)

// RecordTick writes an attempt, or a success, for sweep. The time is the
// writer's, bounded by the database's own clock (a replica whose clock runs
// ahead cannot record a time later than now, which every reader would take
// for a fresh success). Both columns move with GREATEST, so a write older than
// the stored time (a replica with a slow clock, or a delayed write) leaves it
// where it was, and a stored time later than now, from a writer before the
// bound, falls back to now. A success also counts as an attempt, so a row
// whose attempt write was lost still has both. replica follows the newest
// attempt.
func (s *SweepTicks) RecordTick(ctx context.Context, sweep, replica string, success bool, at time.Time) error {
	var succeeded *time.Time
	if success {
		succeeded = &at
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sweep_ticks AS t (sweep, attempted_at, succeeded_at, replica)
		VALUES ($1, LEAST($2::timestamptz, now()),
			CASE WHEN $3::timestamptz IS NULL THEN NULL ELSE LEAST($3::timestamptz, now()) END, $4)
		ON CONFLICT (sweep) DO UPDATE SET
			replica      = CASE WHEN EXCLUDED.attempted_at >= LEAST(t.attempted_at, now()) THEN EXCLUDED.replica ELSE t.replica END,
			attempted_at = GREATEST(LEAST(t.attempted_at, now()), EXCLUDED.attempted_at),
			succeeded_at = GREATEST(CASE WHEN t.succeeded_at > now() THEN now() ELSE t.succeeded_at END, EXCLUDED.succeeded_at)`,
		sweep, at, succeeded, replica)
	if err != nil {
		return fmt.Errorf("db: record sweep tick %q: %w", sweep, err)
	}
	return nil
}

// Ticks reads every sweep's record. A time later than the database's now, left by a writer that did not bound it,
// is first set to now, so it ages from here like any other success and cannot hold a stalled sweep fresh.
func (s *SweepTicks) Ticks(ctx context.Context) (map[string]sweephealth.Tick, error) {
	if _, err := s.pool.Exec(ctx, `UPDATE sweep_ticks SET
			attempted_at = LEAST(attempted_at, now()),
			succeeded_at = CASE WHEN succeeded_at > now() THEN now() ELSE succeeded_at END
		WHERE attempted_at > now() OR succeeded_at > now()`); err != nil {
		return nil, fmt.Errorf("db: bound sweep ticks: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT sweep, attempted_at, succeeded_at, replica FROM sweep_ticks`)
	if err != nil {
		return nil, fmt.Errorf("db: read sweep ticks: %w", err)
	}
	defer rows.Close()
	out := map[string]sweephealth.Tick{}
	for rows.Next() {
		var name string
		var tk sweephealth.Tick
		var succeeded *time.Time
		if err := rows.Scan(&name, &tk.AttemptedAt, &succeeded, &tk.Replica); err != nil {
			return nil, fmt.Errorf("db: scan sweep tick: %w", err)
		}
		if succeeded != nil {
			tk.SucceededAt = *succeeded
		}
		out[name] = tk
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: read sweep ticks: %w", err)
	}
	return out, nil
}
