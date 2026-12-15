// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The runner pool catalogue read: every live pool a caller's reach holds, with its use policy and members,
// in one order that a cursor can continue.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ListRunnerPoolCatalogue returns the live organization pools and owner's own live user pools
// (with all, every person's: the organisation's first, then owner's own), by name, each with its use policy, remote-hosted
// members, the count of owner's own claimed runners it holds and the ids of owner's runners in it.
func (s PG) ListRunnerPoolCatalogue(ctx context.Context, owner string, all bool) ([]RunnerPoolCatalogueRow, error) {
	return s.catalogueRows(ctx, owner, all, nil, nil)
}

// ListRunnerPoolCatalogueAfter returns the rows ListRunnerPoolCatalogue would list after after, in its order.
func (s PG) ListRunnerPoolCatalogueAfter(ctx context.Context, owner string, all bool, after RunnerPoolCursor) ([]RunnerPoolCatalogueRow, error) {
	return s.catalogueRows(ctx, owner, all, nil, &after)
}

// GetRunnerPoolCatalogueRow returns the catalogue row of pool id when ListRunnerPoolCatalogue's reach holds it.
func (s PG) GetRunnerPoolCatalogueRow(ctx context.Context, owner string, all bool, id uuid.UUID) (RunnerPoolCatalogueRow, error) {
	rows, err := s.catalogueRows(ctx, owner, all, &id, nil)
	if err != nil {
		return RunnerPoolCatalogueRow{}, err
	}
	if len(rows) == 0 {
		return RunnerPoolCatalogueRow{}, ErrNotFound
	}
	return rows[0], nil
}

// catalogueRows is the catalogue read: one pool when id is set, and the rows after a position when after is set.
func (s PG) catalogueRows(ctx context.Context, owner string, all bool, id *uuid.UUID, after *RunnerPoolCursor) ([]RunnerPoolCatalogueRow, error) {
	const q = `
		SELECT p.id, p.name, p.scope, COALESCE(p.owner, ''), p.state, p.revision, p.limits, p.created_at, p.updated_at, p.recording,
		       u.subjects, u.revision, u.updated_by, u.updated_at,
		       COALESCE((SELECT array_agg(m.remote_runner_id ORDER BY m.remote_runner_id) FROM runner_pool_members m
		                 WHERE m.pool_id = p.id AND m.remote_runner_id IS NOT NULL), '{}'),
		       COALESCE((SELECT array_agg(m.runner_id::text ORDER BY m.runner_id::text) FROM runner_pool_members m JOIN runners r ON r.id = m.runner_id
		                 WHERE m.pool_id = p.id AND r.owner_kind = 'org'), '{}'),
		       (SELECT count(*) FROM runner_pool_members m JOIN runners r ON r.id = m.runner_id
		         WHERE m.pool_id = p.id AND r.owner = $1 AND r.state = 'claimed'),
		       COALESCE((SELECT array_agg(m.runner_id ORDER BY m.runner_id) FROM runner_pool_members m JOIN runners r ON r.id = m.runner_id
		                 WHERE m.pool_id = p.id AND r.owner = $1 AND $1 <> ''), '{}')
		FROM runner_pools p LEFT JOIN runner_pool_use_policies u ON u.pool_id = p.id
		WHERE p.state <> 'deleted' AND ($3 OR p.owner IS NULL OR p.owner = $1)
		  AND ($4::uuid IS NULL OR p.id = $4)
		  AND ($5::text IS NULL OR
		       (CASE WHEN p.owner IS NULL THEN 0 WHEN p.owner = $1 THEN 1 ELSE 2 END, lower(p.name), p.id) >
		       (CASE WHEN $5 = '' THEN 0 WHEN $5 = $1 THEN 1 ELSE 2 END, lower($6::text), $7::uuid))
		ORDER BY CASE WHEN p.owner IS NULL THEN 0 WHEN p.owner = $1 THEN 1 ELSE 2 END, lower(p.name), p.id LIMIT $2`
	limit := RunnerPoolsMax + RunnerPoolsPerOwnerMax
	if all {
		limit = RunnerPoolsOversightMax + 1
	}
	var cursorOwner, cursorName *string
	var cursorID *uuid.UUID
	if after != nil {
		cursorOwner, cursorName, cursorID = &after.Owner, &after.Name, &after.ID
	}
	return collect(ctx, s.Pool, "list", "runner pools", q, []any{owner, limit, all, id, cursorOwner, cursorName, cursorID}, func(row pgx.Row) (RunnerPoolCatalogueRow, error) {
		var r RunnerPoolCatalogueRow
		var scope, state, recording string
		var subjects, limits []byte
		var polRev *int64
		var polBy *string
		var polAt *time.Time
		if err := row.Scan(&r.Pool.ID, &r.Pool.Name, &scope, &r.Pool.Owner, &state, &r.Pool.Revision, &limits, &r.Pool.CreatedAt, &r.Pool.UpdatedAt, &recording,
			&subjects, &polRev, &polBy, &polAt, &r.ExecutorIDs, &r.OrgRunnerIDs, &r.OwnRunners, &r.OwnRunnerIDs); err != nil {
			return r, fmt.Errorf("store: scan runner pool catalogue: %w", err)
		}
		r.Pool.Scope, r.Pool.State, r.Pool.Recording = types.RunnerPoolScope(scope), types.RunnerPoolState(state), types.RecordingRequirement(recording)
		var err error
		if r.Pool.Limits, err = unmarshalPoolLimits(limits); err != nil {
			return r, err
		}
		if subjects != nil {
			pol := types.RunnerPoolUsePolicy{PoolID: r.Pool.ID, Revision: *polRev, UpdatedBy: *polBy, UpdatedAt: *polAt}
			if err := json.Unmarshal(subjects, &pol.Subjects); err != nil {
				return r, fmt.Errorf("store: unmarshal runner pool use policy: %w", err)
			}
			r.Policy = &pol
		}
		return r, nil
	})
}
