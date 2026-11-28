// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Run identities owed a revoke (pending_identity_revokes): one minted for a run whose row was refused.
package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// PendingIdentityRevoke is a run identity no run row holds, owed a revoke.
type PendingIdentityRevoke struct {
	RunID    uuid.UUID
	SPIFFEID string
	// Attempts counts the claims taken, this one included.
	Attempts int
}

// PendingIdentityRevokes keeps the run identities owed a revoke until one succeeds. Optional for RunLeaser's
// reason: the api layer type-asserts, and production is always PG.
type PendingIdentityRevokes interface {
	// AddPendingIdentityRevoke records that run id's identity is owed a revoke, due at once. A row already there
	// is kept as it is.
	AddPendingIdentityRevoke(ctx context.Context, runID uuid.UUID, spiffeID string) error
	// ClaimPendingIdentityRevokes takes up to limit rows due at the database's now(), the longest due first. Each
	// claim counts the try and moves the row's next try out (30 seconds, doubled with each try, at most an hour),
	// so a try that fails is retried after it and another replica skips a row being claimed.
	ClaimPendingIdentityRevokes(ctx context.Context, limit int) ([]PendingIdentityRevoke, error)
	// DeletePendingIdentityRevoke deletes run id's row once its revoke succeeded; no row is no error.
	DeletePendingIdentityRevoke(ctx context.Context, runID uuid.UUID) error
}

var _ PendingIdentityRevokes = PG{}

// AddPendingIdentityRevoke — see PendingIdentityRevokes.
func (s PG) AddPendingIdentityRevoke(ctx context.Context, runID uuid.UUID, spiffeID string) error {
	if _, err := s.Pool.Exec(ctx, `INSERT INTO pending_identity_revokes (run_id, spiffe_id) VALUES ($1, $2)
		ON CONFLICT (run_id) DO NOTHING`, runID, spiffeID); err != nil {
		return fmt.Errorf("store: add pending identity revoke: %w", err)
	}
	return nil
}

// ClaimPendingIdentityRevokes — see PendingIdentityRevokes.
func (s PG) ClaimPendingIdentityRevokes(ctx context.Context, limit int) ([]PendingIdentityRevoke, error) {
	rows, err := s.Pool.Query(ctx, `
		UPDATE pending_identity_revokes p
		   SET attempts = p.attempts + 1,
		       next_attempt_at = now() + least(interval '1 hour', interval '30 seconds' * power(2, least(p.attempts, 7)))
		 WHERE p.run_id IN (SELECT run_id FROM pending_identity_revokes WHERE next_attempt_at <= now()
		                     ORDER BY next_attempt_at, run_id LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING p.run_id, p.spiffe_id, p.attempts`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: claim pending identity revokes: %w", err)
	}
	defer rows.Close()
	var out []PendingIdentityRevoke
	for rows.Next() {
		var p PendingIdentityRevoke
		if err := rows.Scan(&p.RunID, &p.SPIFFEID, &p.Attempts); err != nil {
			return nil, fmt.Errorf("store: claim pending identity revokes: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: claim pending identity revokes: %w", err)
	}
	return out, nil
}

// DeletePendingIdentityRevoke — see PendingIdentityRevokes.
func (s PG) DeletePendingIdentityRevoke(ctx context.Context, runID uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM pending_identity_revokes WHERE run_id = $1`, runID); err != nil {
		return fmt.Errorf("store: delete pending identity revoke: %w", err)
	}
	return nil
}
