// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// A decision the audit spool held reaches the store when the drain appends it, after its own time. Its effects on
// the run are applied then, at that time: the clocks below move to it but never back and never past now, under the
// same live-run guard as TouchRun and StampRunActive.

// TouchRunAt moves a live run's idle clock (updated_at) to at, when at is later than it and not past now().
func (s PG) TouchRunAt(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE agent_runs SET updated_at = LEAST(now(), $3)
		WHERE id = $1 AND state = ANY($2) AND updated_at < LEAST(now(), $3)`, id, nonTerminalStateStrings(), at)
	if err != nil {
		return fmt.Errorf("store: touch run at: %w", err)
	}
	return nil
}

// StampRunActiveAt moves a live run's presence clock (active_at) to at, when at is later than it, or it is unset,
// and not past now(). Like StampRunActive it never thaws.
func (s PG) StampRunActiveAt(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE agent_runs SET active_at = LEAST(now(), $3)
		WHERE id = $1 AND state = ANY($2) AND (active_at IS NULL OR active_at < LEAST(now(), $3))`, id, nonTerminalStateStrings(), at)
	if err != nil {
		return fmt.Errorf("store: stamp run active at: %w", err)
	}
	return nil
}

// laterUpstreamFaultSQL finds an egress row of the run that carries an upstream fault or recovery and whose time is
// after $2. recorded_at bounds the partitions read: a row whose time is after $2 was recorded after $3, the caller's
// $2 less the furthest a row's time may lie ahead of its recording.
const laterUpstreamFaultSQL = `
	SELECT EXISTS (
		SELECT 1 FROM audit_events
		WHERE run_id = $1 AND time > $2 AND recorded_at > $3
		  AND action LIKE 'egress.%' AND data->>'upstream_fault' IS NOT NULL)`

// LaterUpstreamFault reports whether the store holds an upstream fault or recovery for the run that is later, by row
// time, than at. The run's failure hint follows the latest such row, so a fault row that arrives after a later one
// leaves the hint alone. since is the earliest recorded_at such a row can have.
func (s PG) LaterUpstreamFault(ctx context.Context, runID uuid.UUID, at, since time.Time) (bool, error) {
	var later bool
	if err := s.Pool.QueryRow(ctx, laterUpstreamFaultSQL, runID, at, since).Scan(&later); err != nil {
		return false, fmt.Errorf("store: read later upstream fault: %w", err)
	}
	return later, nil
}
