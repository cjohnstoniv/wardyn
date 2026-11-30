// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// SpendApprovalOnce spends a `once` Azure DevOps capability approval: it
// writes jti into the row's minted_jti if, and only if, nothing has spent it
// yet. spent=false means another request already did, or the row is not an
// approved, once-scoped escalation of runID, or it was raised under a policy
// no longer in force, or by another subject, and the caller must not forward.
// The empty-minted_jti condition is the whole exactly-once argument: two
// concurrent re-resolves both reach this UPDATE, Postgres serialises them on
// the row, and the second finds the column already written.
//
// The raiser passes the gate first (raiseStampTx, under the subject's share
// lock): one the store cannot tie to the policy in force gets
// types.ErrApprovalPolicyUnknown and nothing is written.
//
// Not part of the Store interface (see ResolveReauthApproval): the api
// package type-asserts for it.
func (s PG) SpendApprovalOnce(ctx context.Context, id, runID uuid.UUID, jti string) (bool, error) {
	if jti == "" {
		return false, fmt.Errorf("store: SpendApprovalOnce: an empty jti would leave the approval unspent")
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("store: begin spend once approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stamp, err := raiseStampTx(ctx, tx, runID, types.ApprovalToolCall)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE approvals SET minted_jti = $2
		WHERE id = $1 AND run_id = $3 AND minted_jti = '' AND state = 'APPROVED' AND kind = 'tool_call'
		  AND decision_scope = 'once' AND grant_id IS NOT NULL AND policy_mcp_server = $4
		  AND approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server)`,
		id, jti, runID, stamp.MCPServer)
	if err != nil {
		return false, fmt.Errorf("store: spend once approval: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: commit spend once approval: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// EndPolicyStaleEscalation ends one Azure DevOps escalation approval of runID that is no longer current for its
// raiser's subject: a `run` capability, or a `once` one nobody spent. In one transaction, under the subject's
// share lock (raiseStampTx, whose error is returned with nothing written), the row goes APPROVED to CANCELLED
// by the system as policy_changed and ev, its approval.cancel row, commits with it. ended=false means the row
// is not one of those, or an abandon that committed first made it current again; nothing is written then.
// After the commit, and only for an ended row, the SIEM gets ev as committed (PrevHash and RowHash set), as
// ResolveReauthApproval's tail does.
//
// Not part of the Store interface (see SpendApprovalOnce): the api package type-asserts for it.
func (s PG) EndPolicyStaleEscalation(ctx context.Context, id, runID uuid.UUID, ev types.AuditEvent) (bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("store: begin end stale escalation tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stamp, err := raiseStampTx(ctx, tx, runID, types.ApprovalToolCall)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE approvals SET state = 'CANCELLED', decided_at = now(), decided_by = 'system', reason = 'policy_changed'
		WHERE id = $1 AND run_id = $2 AND kind = 'tool_call' AND grant_id IS NOT NULL AND state = 'APPROVED'
		  AND (decision_scope = 'run' OR (decision_scope = 'once' AND minted_jti = ''))
		  AND `+approvalPolicySubjectSQL+` = $3
		  AND NOT approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server)`,
		id, runID, stamp.MCPServer)
	if err != nil {
		return false, fmt.Errorf("store: end stale escalation: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	if err := InsertAuditEventTx(ctx, tx, &ev); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: commit end stale escalation: %w", err)
	}
	if s.SIEM != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), ev)
	}
	return true, nil
}
