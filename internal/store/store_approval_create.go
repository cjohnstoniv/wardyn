// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// An approval's insert: its admission, its policy stamp, and what is written with it in one transaction.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CreateApproval inserts a new approval request. With approval notifications configured it also
// inserts the approval's outbox rows in the same transaction, so no crash can leave an approval nobody
// was told about; without them the INSERT is the only write. A push_content raise's path list on ctx
// (WithPushPathList) is stored, with its audit row, in the same transaction.
func (s PG) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	scopeJSON, err := json.Marshal(a.RequestedScope)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: marshal approval scope: %w", err)
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: begin approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	profileID, err := admitApproval(ctx, tx, a.RunID)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	// The store names the policy the raiser enforces, under the subject's lock; a caller's stamp is never kept.
	stamp, err := raiseStampTx(ctx, tx, a.RunID, a.Kind)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	list, withList := pushPathListOf(ctx, a)
	if withList {
		if _, n, err := lockRunPushPathLists(ctx, tx, a.ID, a.RunID); err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: count push path lists: %w", err)
		} else if n >= list.Limit {
			return types.ApprovalRequest{}, ErrPushPathListCap
		}
	}
	// A zero RequestedAt (pgx sends Go's zero time as 0001-01-01, never NULL) means the database's
	// clock, so the raise and its rejoin stamp share one; an explicit time is stored as given.
	// INSERT omits decision_scope/decision_expires_at: their SQL DEFAULTs already
	// mean "no decision"; RETURNING names them so the caller sees those defaults.
	const q = `
		INSERT INTO approvals (` + approvalInsertCols + `)
		VALUES ($1,$2,$3,$4,$5,$6,COALESCE(NULLIF($7::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),$8,$9,$10,$11,$12,$13,$14)
		RETURNING ` + approvalCols
	out, err := scanApproval(tx.QueryRow(ctx, q,
		a.ID, a.RunID, a.GrantID, string(a.Kind), scopeJSON, string(a.State), a.RequestedAt,
		a.DecidedAt, a.DecidedBy, a.MintedJTI, a.Reason, stamp.Generation, stamp.Digest, stamp.MCPServer,
	))
	if err != nil {
		// A partial unique index rejecting the insert means a concurrent raise
		// already persisted the open PENDING row; surface a sentinel so
		// RequestApproval can dedup to the winner instead of erroring. The deferred
		// rollback is what makes the loser enqueue nothing.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return types.ApprovalRequest{}, ErrDuplicatePending
		}
		return types.ApprovalRequest{}, err
	}
	if withList {
		if err := insertPushPathListTx(ctx, tx, out.ID, list.List, &list.Audit); err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: store push path list: %w", err)
		}
	}
	enq := notify.NewEnqueue(out.Kind, profileID)
	var raised, queued int64
	if enq.On() {
		const src = `WITH ins AS (SELECT $1::uuid AS id, $2::uuid AS run_id, $3::timestamptz AS requested_at)`
		args := append([]any{out.ID, out.RunID, out.RequestedAt}, enq.Args()...)
		if err := tx.QueryRow(ctx, src+enq.Tail(4), args...).Scan(&raised, &queued); err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: enqueue approval notifications: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: commit approval: %w", err)
	}
	enq.Done(ctx, out.ID, out.RunID, raised, queued)
	if withList {
		s.emitPushPathListRow(ctx, &list.Audit)
	}
	return out, nil
}
