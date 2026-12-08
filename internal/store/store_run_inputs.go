// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RunInput is one uploaded run input without its bytes (run_inputs, features.run_inputs).
type RunInput struct {
	ID        uuid.UUID
	Owner     string
	Name      string
	Size      int64
	SHA256    string
	CreatedAt time.Time
	ExpiresAt time.Time
	RunID     *uuid.UUID
}

// RunInputStore keeps the bytes a caller uploads once and names in a run's create. A store without it answers
// 501 run_inputs_unavailable at the doors, and reads count 0 at dispatch, since such a store cannot have bound any.
type RunInputStore interface {
	// InsertRunInput stores data under a fresh id, refusing ErrRunInputQuota past the owner's unbound caps.
	InsertRunInput(ctx context.Context, in RunInput, data []byte, maxCount int, maxBytes int64) (RunInput, error)
	// GetRunInputsUnbound returns the owner's unbound, unexpired inputs among ids (preflight's read).
	GetRunInputsUnbound(ctx context.Context, owner string, ids []uuid.UUID) ([]RunInput, error)
	// DeleteRunInput deletes one of owner's unbound inputs; false when there is none.
	DeleteRunInput(ctx context.Context, owner string, id uuid.UUID) (RunInput, bool, error)
	// RunInputCount returns agent_runs.input_count for runID.
	RunInputCount(ctx context.Context, runID uuid.UUID) (int, error)
	// MarkRunInputsStaged sets agent_runs.inputs_staged_at = now() for runID.
	MarkRunInputsStaged(ctx context.Context, runID uuid.UUID) error
	// ListRunInputs returns runID's bound inputs, ordered by id, without their bytes.
	ListRunInputs(ctx context.Context, runID uuid.UUID) ([]RunInput, error)
	// ReadRunInput returns the bytes of input id bound to runID; ErrNotFound otherwise.
	ReadRunInput(ctx context.Context, runID, id uuid.UUID) (RunInput, []byte, error)
	// DeleteSpentRunInputs deletes unbound inputs past expires_at and bound inputs whose run is terminal.
	DeleteSpentRunInputs(ctx context.Context, limit int) (unbound, bound int, err error)
	// DeleteRunInputsOf deletes every input owner uploaded, bound or not (person erasure).
	DeleteRunInputsOf(ctx context.Context, owner string) (int64, error)
}

var _ RunInputStore = PG{}

// ErrRunInputQuota is InsertRunInput's refusal: the owner already holds the most unbound inputs, or bytes of them.
var ErrRunInputQuota = errors.New("store: the owner holds too many unbound run inputs")

// ErrRunInputUnavailable is the run insert's refusal: a named input is not the creator's, is bound or has expired.
var ErrRunInputUnavailable = errors.New("store: a named run input is not the creator's, is bound or has expired")

const runInputCols = `id, owner, name, size, sha256, created_at, expires_at, run_id`

func scanRunInput(row pgx.Row) (RunInput, error) {
	var in RunInput
	err := row.Scan(&in.ID, &in.Owner, &in.Name, &in.Size, &in.SHA256, &in.CreatedAt, &in.ExpiresAt, &in.RunID)
	return in, err
}

func (s PG) InsertRunInput(ctx context.Context, in RunInput, data []byte, maxCount int, maxBytes int64) (RunInput, error) {
	var out RunInput
	err := s.inTx(ctx, func(q Querier) error {
		// A hash collision only makes two owners' uploads take turns.
		if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('run_inputs:' || $1, 0))`, in.Owner); err != nil {
			return fmt.Errorf("store: lock run inputs: %w", err)
		}
		var n int
		var held int64
		if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(size), 0) FROM run_inputs
			WHERE owner = $1 AND run_id IS NULL AND expires_at > now()`, in.Owner).Scan(&n, &held); err != nil {
			return fmt.Errorf("store: count unbound run inputs: %w", err)
		}
		if n >= maxCount || held+in.Size > maxBytes {
			return ErrRunInputQuota
		}
		var err error
		out, err = scanRunInput(q.QueryRow(ctx, `INSERT INTO run_inputs (id, owner, name, size, sha256, data, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+runInputCols,
			uuid.New(), in.Owner, in.Name, in.Size, in.SHA256, data, in.ExpiresAt))
		if err != nil {
			return fmt.Errorf("store: insert run input: %w", err)
		}
		return nil
	})
	return out, err
}

func (s PG) GetRunInputsUnbound(ctx context.Context, owner string, ids []uuid.UUID) ([]RunInput, error) {
	return collect(ctx, s.Pool, "read", "run inputs", `SELECT `+runInputCols+` FROM run_inputs
		WHERE owner = $1 AND id = ANY($2) AND run_id IS NULL AND expires_at > now() ORDER BY id`,
		[]any{owner, ids}, scanRunInput)
}

func (s PG) DeleteRunInput(ctx context.Context, owner string, id uuid.UUID) (RunInput, bool, error) {
	in, err := scanRunInput(s.Pool.QueryRow(ctx, `DELETE FROM run_inputs WHERE id = $1 AND owner = $2 AND run_id IS NULL
		RETURNING `+runInputCols, id, owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return RunInput{}, false, nil
	}
	if err != nil {
		return RunInput{}, false, fmt.Errorf("store: delete run input: %w", err)
	}
	return in, true, nil
}

func (s PG) RunInputCount(ctx context.Context, runID uuid.UUID) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT input_count FROM agent_runs WHERE id = $1`, runID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("store: read run input count: %w", err)
	}
	return n, nil
}

func (s PG) MarkRunInputsStaged(ctx context.Context, runID uuid.UUID) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET inputs_staged_at = now() WHERE id = $1`, runID)
	if err != nil {
		return fmt.Errorf("store: mark run inputs staged: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s PG) ListRunInputs(ctx context.Context, runID uuid.UUID) ([]RunInput, error) {
	return collect(ctx, s.Pool, "list", "run inputs", `SELECT `+runInputCols+` FROM run_inputs WHERE run_id = $1 ORDER BY id`,
		[]any{runID}, scanRunInput)
}

func (s PG) ReadRunInput(ctx context.Context, runID, id uuid.UUID) (RunInput, []byte, error) {
	var in RunInput
	var data []byte
	err := s.Pool.QueryRow(ctx, `SELECT `+runInputCols+`, data FROM run_inputs WHERE run_id = $1 AND id = $2`, runID, id).
		Scan(&in.ID, &in.Owner, &in.Name, &in.Size, &in.SHA256, &in.CreatedAt, &in.ExpiresAt, &in.RunID, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunInput{}, nil, ErrNotFound
	}
	if err != nil {
		return RunInput{}, nil, fmt.Errorf("store: read run input: %w", err)
	}
	return in, data, nil
}

func (s PG) DeleteSpentRunInputs(ctx context.Context, limit int) (unbound, bound int, err error) {
	err = s.Pool.QueryRow(ctx, `
		WITH spent AS (
			SELECT i.id FROM run_inputs i LEFT JOIN agent_runs r ON r.id = i.run_id
			 WHERE (i.run_id IS NULL AND i.expires_at <= now()) OR (i.run_id IS NOT NULL AND r.state = ANY($2))
			 ORDER BY i.created_at, i.id LIMIT $1 FOR UPDATE OF i SKIP LOCKED),
		gone AS (DELETE FROM run_inputs WHERE id IN (SELECT id FROM spent) RETURNING run_id)
		SELECT count(*) FILTER (WHERE run_id IS NULL), count(*) FILTER (WHERE run_id IS NOT NULL) FROM gone`,
		limit, retentionTerminalStates).Scan(&unbound, &bound)
	if err != nil {
		return 0, 0, fmt.Errorf("store: delete spent run inputs: %w", err)
	}
	return unbound, bound, nil
}

func (s PG) DeleteRunInputsOf(ctx context.Context, owner string) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM run_inputs WHERE owner = $1`, owner)
	if err != nil {
		return 0, fmt.Errorf("store: delete run inputs of a person: %w", err)
	}
	return tag.RowsAffected(), nil
}

// insertRunChildren writes what hangs off the run just inserted on q, the same transaction: its extra containers
// the pod adoption it carries, and the run inputs it binds.
func insertRunChildren(ctx context.Context, q queryRower, runID uuid.UUID, r types.AgentRun, containers []types.RunExtraContainer) error {
	if err := lockRunAncestors(ctx, q, r); err != nil {
		return err
	}
	if err := copyParentToolDigests(ctx, q, runID, r); err != nil {
		return err
	}
	if err := insertRunContainers(ctx, q, runID, containers); err != nil {
		return err
	}
	if r.PodAdoption != nil {
		if err := insertRunPodAdoption(ctx, q, runID, *r.PodAdoption); err != nil {
			return err
		}
	}
	return bindRunInputs(ctx, q, runID, r.CreatedBy, r.InputIDs)
}

// bindRunInputs binds ids to runID when owner uploaded all of them, unbound and unexpired, and stamps the run's
// input_count; fewer rows is ErrRunInputUnavailable and the run's insert rolls back with it.
func bindRunInputs(ctx context.Context, q queryRower, runID uuid.UUID, owner string, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	var bound int
	if err := q.QueryRow(ctx, `WITH b AS (UPDATE run_inputs SET run_id = $1
		 WHERE id = ANY($2) AND owner = $3 AND run_id IS NULL AND expires_at > now() RETURNING 1) SELECT count(*) FROM b`,
		runID, ids, owner).Scan(&bound); err != nil {
		return fmt.Errorf("store: bind run inputs: %w", err)
	}
	if bound != len(ids) {
		return ErrRunInputUnavailable
	}
	var id uuid.UUID
	if err := q.QueryRow(ctx, `UPDATE agent_runs SET input_count = $2 WHERE id = $1 RETURNING id`, runID, bound).Scan(&id); err != nil {
		return fmt.Errorf("store: record run input count: %w", err)
	}
	return nil
}
