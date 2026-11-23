// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Walls for runs placed on a registered runner (migration 0400_runner_walls).
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RunnerWalls is a runner's stored walls with the version a write must name to replace them.
type RunnerWalls struct {
	Spec      types.PersonalWallsSpec
	Version   int64
	UpdatedAt time.Time
}

// RunnerWallsStore persists one narrow-only walls document per registered runner. Like PrincipalPrefStore it is
// not part of Store, so the api test doubles need not grow it; the api type-asserts and treats its absence as
// "no runner walls".
type RunnerWallsStore interface {
	// GetRunnerWalls returns the runner's walls and true, or false when none were saved. A stored document
	// that does not decode is an error, never no walls.
	GetRunnerWalls(ctx context.Context, runnerID uuid.UUID) (RunnerWalls, bool, error)
	// PutRunnerWalls saves the runner's walls, written by `by`, and returns the new version. version is the
	// stored version being replaced, or 0 when nothing is stored yet; any other value is ErrConflict.
	PutRunnerWalls(ctx context.Context, runnerID uuid.UUID, spec types.PersonalWallsSpec, by string, version int64) (int64, error)
	// DeleteRunnerWalls removes the runner's walls at the stored version: ErrNotFound when none are
	// saved, ErrConflict when version is not the stored one.
	DeleteRunnerWalls(ctx context.Context, runnerID uuid.UUID, version int64) error
}

var _ RunnerWallsStore = PG{}

func (s PG) GetRunnerWalls(ctx context.Context, runnerID uuid.UUID) (RunnerWalls, bool, error) {
	var (
		raw []byte
		out RunnerWalls
	)
	err := s.Pool.QueryRow(ctx, `SELECT spec, version, updated_at FROM runner_walls WHERE runner_id = $1`, runnerID).Scan(&raw, &out.Version, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunnerWalls{}, false, nil
	}
	if err != nil {
		return RunnerWalls{}, false, fmt.Errorf("store: read runner walls: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out.Spec); err != nil {
		return RunnerWalls{}, false, fmt.Errorf("store: read runner walls: %w", err)
	}
	return out, true, nil
}

func (s PG) PutRunnerWalls(ctx context.Context, runnerID uuid.UUID, spec types.PersonalWallsSpec, by string, version int64) (int64, error) {
	if by == "" {
		return 0, errors.New("store: put runner walls: a writer is required")
	}
	doc, err := json.Marshal(spec)
	if err != nil {
		return 0, fmt.Errorf("store: put runner walls: %w", err)
	}
	var next int64
	if version == 0 {
		err = s.Pool.QueryRow(ctx, `
			INSERT INTO runner_walls (runner_id, spec, updated_by) VALUES ($1, $2, $3)
			ON CONFLICT (runner_id) DO NOTHING
			RETURNING version`, runnerID, doc, by).Scan(&next)
	} else {
		err = s.Pool.QueryRow(ctx, `
			UPDATE runner_walls SET spec = $2, updated_by = $3, version = version + 1, updated_at = now()
			WHERE runner_id = $1 AND version = $4
			RETURNING version`, runnerID, doc, by, version).Scan(&next)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrConflict
	case isForeignKeyViolation(err):
		return 0, ErrNotFound
	case err != nil:
		return 0, fmt.Errorf("store: put runner walls: %w", err)
	}
	return next, nil
}

func (s PG) DeleteRunnerWalls(ctx context.Context, runnerID uuid.UUID, version int64) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM runner_walls WHERE runner_id = $1 AND version = $2`, runnerID, version)
	if err != nil {
		return fmt.Errorf("store: delete runner walls: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var stored int64
	err = s.Pool.QueryRow(ctx, `SELECT version FROM runner_walls WHERE runner_id = $1`, runnerID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete runner walls: %w", err)
	}
	return ErrConflict
}
