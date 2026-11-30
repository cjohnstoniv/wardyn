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

// StampApprovalRejoin records that a held request re-entered the hold on approval id, and returns
// the row. The stamp is the database's clock, never a replica's, and never earlier than
// requested_at (which the database wrote too, unless a caller stored an explicit time), so a skewed
// replica cannot order a rejoin before the row it rejoins. Only a PENDING row of runID and kind is stamped; for any other ok is false,
// so a rejoin never reaches another run's row or one already decided.
//
// The raiser in ctx passes the policy gate first, under its lock, and its error is returned
// (types.ErrApprovalPolicyUnknown). A bound row is joined only when it is the raiser's own subject's (its
// stamp's key, or an unstamped MCP egress hold's server label) and its stamp is the raiser's. A row of that
// subject raised under an earlier policy is closed as policy_changed and returned, not joined, with a
// *types.ApprovalPolicyChangedError.
func (s PG) StampApprovalRejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: begin approval rejoin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stamp, err := raiseStampTx(ctx, tx, runID, kind)
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	var subject string
	row, err := scanApproval(rowWithTail{tx.QueryRow(ctx, `SELECT `+approvalCols+`, `+approvalPolicySubjectSQL+` FROM approvals
		WHERE id = $1 AND run_id = $2 AND kind = $3 AND state = 'PENDING' FOR UPDATE`, id, runID, string(kind)), &subject})
	if errors.Is(err, ErrNotFound) {
		return types.ApprovalRequest{}, false, nil
	}
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	if !types.PolicyExemptKind(kind) {
		if subject != stamp.MCPServer {
			return types.ApprovalRequest{}, false, nil // another subject's row: a stamp's key, or an unstamped hold's label
		}
		if row.PolicyChanged {
			return rejoinClosesStale(ctx, tx, row, stamp)
		}
		if (types.ApprovalPolicyStamp{Generation: row.PolicyGeneration, Digest: row.PolicyDigest, MCPServer: row.PolicyMCPServer}) != stamp {
			return types.ApprovalRequest{}, false, nil
		}
	}
	const q = `
		UPDATE approvals SET last_rejoined_at = GREATEST(now(), requested_at)
		WHERE id = $1 AND run_id = $2 AND kind = $3 AND state = 'PENDING'
		RETURNING ` + approvalCols
	ap, err := scanApproval(tx.QueryRow(ctx, q, id, runID, string(kind)))
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: commit approval rejoin: %w", err)
	}
	return ap, true, nil
}

// rejoinClosesStale closes a rejoined row raised under an earlier policy, under the lock the raiser's gate
// took, and returns it with the refusal. A row the close does not take (it is not the raiser's subject's) is
// not joined.
func rejoinClosesStale(ctx context.Context, tx pgx.Tx, row types.ApprovalRequest, stamp types.ApprovalPolicyStamp) (types.ApprovalRequest, bool, error) {
	closed, ok, err := closePolicyStaleTx(ctx, tx, row.ID, stamp.MCPServer)
	if err != nil || !ok {
		return types.ApprovalRequest{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: commit an approval's policy close: %w", err)
	}
	return closed, false, &types.ApprovalPolicyChangedError{
		RaisedGeneration: closed.PolicyGeneration, CurrentGeneration: stamp.Generation,
		RaisedDigest: closed.PolicyDigest, CurrentDigest: stamp.Digest, MCPServer: stamp.MCPServer,
	}
}
