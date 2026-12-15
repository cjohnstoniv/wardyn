// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TeardownOwed is the durable "teardown owed" mark on agent_runs.teardown_owed_at (migration 0711), set just before
// the api kills a run of a service identity it is ending and cleared once that kill's teardown is confirmed. The kill
// makes the run KILLED before its teardown, so a failed teardown leaves a terminal run that ListNonTerminalRunsBy no
// longer returns; the mark keeps it on ListRunsToEndBy until a later kill confirms it. It is optional: the api reads
// it by type assertion, so the test doubles that embed Store need not carry it.
type TeardownOwed interface {
	// MarkTeardownOwed stamps the run, keeping the first stamp when it is already set.
	MarkTeardownOwed(ctx context.Context, id uuid.UUID) error
	// ClearTeardownOwed removes the stamp; a run with none is left alone.
	ClearTeardownOwed(ctx context.Context, id uuid.UUID) error
	// ListRunsToEndBy is createdBy's runs that have not ended, and those that have but still carry the stamp.
	ListRunsToEndBy(ctx context.Context, createdBy string) ([]types.AgentRun, error)
}

// MarkTeardownOwed — see TeardownOwed.
func (s PG) MarkTeardownOwed(ctx context.Context, id uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx,
		`UPDATE agent_runs SET teardown_owed_at = COALESCE(teardown_owed_at, now()) WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: mark teardown owed: %w", err)
	}
	return nil
}

// ClearTeardownOwed — see TeardownOwed.
func (s PG) ClearTeardownOwed(ctx context.Context, id uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx,
		`UPDATE agent_runs SET teardown_owed_at = NULL WHERE id = $1 AND teardown_owed_at IS NOT NULL`, id); err != nil {
		return fmt.Errorf("store: clear teardown owed: %w", err)
	}
	return nil
}

// ListRunsToEndBy — see TeardownOwed.
func (s PG) ListRunsToEndBy(ctx context.Context, createdBy string) ([]types.AgentRun, error) {
	return collect(ctx, s.Pool, "list", "runs to end by creator", `SELECT `+runCols+` FROM agent_runs
		WHERE created_by = $1 AND (state = ANY($2) OR teardown_owed_at IS NOT NULL) ORDER BY created_at, id`,
		[]any{createdBy, nonTerminalStateNames()}, scanRun)
}

var _ TeardownOwed = PG{}
