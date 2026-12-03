// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunTraceID reads a run's minted trace id for the audit sinks, which stamp it on the run's rows on their way
// out. found is false for a run the table does not hold; the id is "" for an untraced run.
func RunTraceID(ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) (traceID string, found bool, err error) {
	err = pool.QueryRow(ctx, `SELECT trace_id FROM agent_runs WHERE id = $1`, runID).Scan(&traceID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("store: read run trace id: %w", err)
	}
	return traceID, true, nil
}
