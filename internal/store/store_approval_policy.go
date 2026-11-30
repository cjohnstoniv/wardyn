// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The approval policy gate. A bound approval (any kind types.PolicyExemptKind leaves out) is stamped with the
// policy its raiser enforces, named from the request context and never from the body: an MCP server's proxy by
// its server key and its sandbox's sealed digest, the run's proxy by the run's current generation. A raiser the
// store cannot tie to the policy in force is refused with types.ErrApprovalPolicyUnknown, and nothing is
// written or joined. Migration 0455's trigger refuses a decision on a row whose stamp is no longer current.
//
// Lock order, everywhere here: the subject's rows (the run row, or the server's sandbox rows), then the
// approval row. A raise takes its advisory locks before both (admitApproval).

// policyStampForShare is the locking clause raiseStampTx adds to the subject reads.
const policyStampForShare = " FOR SHARE"

// raiseStampTx is the gate with the subject's share lock, held to tx's end: CreateApproval, StampApprovalRejoin
// and ReconcilePolicyStale run it before they touch an approval row.
func raiseStampTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return policyStampOf(ctx, tx, runID, kind, policyStampForShare)
}

// ApprovalPolicyStamp is the gate with plain reads and no lock: the raise's dedup read and the poll use it,
// and the write that follows runs raiseStampTx again under the lock.
func (s PG) ApprovalPolicyStamp(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return policyStampOf(ctx, s.Pool, runID, kind, "")
}

// policyStampOf names the policy the raiser in ctx enforces for a raise of kind on runID. The MCP arm decides
// whenever ctx carries an MCP server key: the MCP door sets the run's claims too, and a run token alone would
// pass the run arm on a one-generation run.
func policyStampOf(ctx context.Context, q Querier, runID uuid.UUID, kind types.ApprovalKind, lock string) (types.ApprovalPolicyStamp, error) {
	if types.PolicyExemptKind(kind) {
		return types.ApprovalPolicyStamp{}, nil
	}
	jti, fromProxy, _ := audit.PolicyTokenOf(ctx, runID)
	if key := audit.MCPSandboxOf(ctx); key != "" {
		if !fromProxy || jti == "" {
			return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
		}
		return mcpPolicyStamp(ctx, q, runID, key, jti, lock)
	}
	if !fromProxy {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown // another run's token, or none
	}
	st, found, err := runPolicyState(ctx, q, runID, lock)
	if err != nil {
		return types.ApprovalPolicyStamp{}, err
	}
	if !found {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	gen := st.CurrentGeneration()
	// The current generation's own start row, read without a lock: ReportProxyStart locks the start row and
	// then the run row, so a lock here could close a cycle with it.
	var cur *string
	var anyStart bool
	if err := q.QueryRow(ctx, `SELECT (SELECT state FROM run_proxy_starts WHERE run_id = $1 AND generation = $2),
		EXISTS (SELECT 1 FROM run_proxy_starts WHERE run_id = $1)`, runID, gen).Scan(&cur, &anyStart); err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("store: read the run's proxy start: %w", err)
	}
	var state types.ProxyStartState
	if cur != nil {
		state = types.ProxyStartState(*cur)
	}
	if !st.EnforcesCurrent(jti, state, anyStart) {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	return types.ApprovalPolicyStamp{Generation: gen, Digest: st.Digest}, nil
}

// mcpPolicyStamp is the MCP arm: every sandbox row of key is ready with one sealed digest, and the presenting
// token is each row's current one. A previous token (renewal, restart, reopen) is refused: admitting it would
// admit an old instance.
func mcpPolicyStamp(ctx context.Context, q Querier, runID uuid.UUID, key, jti, lock string) (types.ApprovalPolicyStamp, error) {
	rows, err := q.Query(ctx, `SELECT state, policy_digest, cp_token_jti FROM run_mcp_sandboxes
		WHERE run_id = $1 AND server_key = $2`+lock, runID, key)
	if err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("store: read the MCP server's sandbox: %w", err)
	}
	defer rows.Close()
	digest, n := "", 0
	for rows.Next() {
		var state, d, cp string
		if err := rows.Scan(&state, &d, &cp); err != nil {
			return types.ApprovalPolicyStamp{}, fmt.Errorf("store: read the MCP server's sandbox: %w", err)
		}
		if state != MCPSandboxReady || d == "" || cp != jti || (n > 0 && d != digest) {
			return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
		}
		digest, n = d, n+1
	}
	if err := rows.Err(); err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("store: read the MCP server's sandbox: %w", err)
	}
	if n == 0 {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	return types.ApprovalPolicyStamp{Digest: digest, MCPServer: key}, nil
}

// runPolicyState reads RunPolicyStateOf's columns in one statement, with lock appended. found is false for a
// run the table does not hold.
func runPolicyState(ctx context.Context, q Querier, runID uuid.UUID, lock string) (st types.RunPolicyState, found bool, err error) {
	var gens []byte
	var jti, prev string
	err = q.QueryRow(ctx, `SELECT policy_digest, policy_generations, COALESCE(token_jti, ''), COALESCE(token_prev_jti, '')
		FROM agent_runs WHERE id = $1`+lock, runID).Scan(&st.Digest, &gens, &jti, &prev)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return types.RunPolicyState{}, false, nil
	case err != nil:
		return types.RunPolicyState{}, false, fmt.Errorf("store: read run policy state: %w", err)
	}
	if err := json.Unmarshal(gens, &st.Generations); err != nil {
		return types.RunPolicyState{}, false, fmt.Errorf("store: read run policy state: %w", err)
	}
	for _, id := range []string{jti, prev} {
		if id != "" {
			st.LiveTokenIDs = append(st.LiveTokenIDs, id)
		}
	}
	return st, true, nil
}

// closePolicyStaleTx closes approval id as policy_changed when it is PENDING, its subject is mcp's ("" for the
// run's proxy) and its stamp is no longer current. It takes no lock and names no caller: its caller already
// holds the subject's lock. A row an abandon made current again, committed first, stays open. ok is false
// when nothing was closed.
func closePolicyStaleTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, mcp string) (types.ApprovalRequest, bool, error) {
	const q = `
		UPDATE approvals SET state='CANCELLED', decided_at=now(), decided_by='system', reason='policy_changed'
		WHERE id=$1 AND state='PENDING' AND policy_mcp_server=$2
		  AND NOT approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server)
		RETURNING ` + approvalCols
	ap, err := scanApproval(tx.QueryRow(ctx, q, id, mcp))
	if errors.Is(err, ErrNotFound) {
		return types.ApprovalRequest{}, false, nil
	}
	if err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: close an approval raised under an earlier policy: %w", err)
	}
	return ap, true, nil
}

// decideApprovalTx is DecideApproval's transaction: the subject's share lock (unless the kind is exempt), then
// decideApprovalSQL inside a savepoint. When the fence refuses it (WA001) the row is closed as policy_changed under
// the same lock and returned with a *types.ApprovalPolicyChangedError carrying the state read under that lock. No
// caller attribution is asked for: the decide route has already authorised the decision.
func (s PG) decideApprovalTx(ctx context.Context, id uuid.UUID, args []any) (types.ApprovalRequest, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: begin decide approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var runID uuid.UUID
	var kind, mcp string
	err = tx.QueryRow(ctx, `SELECT run_id, kind, policy_mcp_server FROM approvals WHERE id = $1`, id).Scan(&runID, &kind, &mcp)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.ApprovalRequest{}, ErrNotFound
	}
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: read approval subject: %w", err)
	}
	if !types.PolicyExemptKind(types.ApprovalKind(kind)) {
		if err := lockApprovalSubject(ctx, tx, runID, mcp); err != nil {
			return types.ApprovalRequest{}, err
		}
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: decide approval savepoint: %w", err)
	}
	a, err := scanApproval(sp.QueryRow(ctx, decideApprovalSQL, args...))
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "WA001":
		if rerr := sp.Rollback(ctx); rerr != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: decide approval savepoint: %w", rerr)
		}
		return refusePolicyStaleTx(ctx, tx, id, runID, mcp)
	case errors.Is(err, ErrNotFound):
		// Distinguish "not PENDING or past its expires_at" from "doesn't exist" by checking existence.
		var exists bool
		if qerr := sp.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM approvals WHERE id=$1)`, id).Scan(&exists); qerr != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: decide approval existence check: %w", qerr)
		}
		if exists {
			return types.ApprovalRequest{}, ErrAlreadyDecided
		}
		return types.ApprovalRequest{}, ErrNotFound
	case err != nil:
		return types.ApprovalRequest{}, err
	}
	if err := sp.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: decide approval savepoint: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: commit decide approval: %w", err)
	}
	return a, nil
}

// lockApprovalSubject takes the share lock of a bound approval's subject: the run row for the run's proxy, the
// server's sandbox rows for an MCP server. It is the lock migration 0455's fence takes, taken first.
func lockApprovalSubject(ctx context.Context, tx pgx.Tx, runID uuid.UUID, mcp string) error {
	var err error
	if mcp == "" {
		_, err = tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR SHARE`, runID)
	} else {
		_, err = tx.Exec(ctx, `SELECT 1 FROM run_mcp_sandboxes WHERE run_id = $1 AND server_key = $2 FOR SHARE`, runID, mcp)
	}
	if err != nil {
		return fmt.Errorf("store: lock the approval's policy subject: %w", err)
	}
	return nil
}

// refusePolicyStaleTx is a refused decision's close, under the subject lock decideApprovalTx took: the row
// closed as policy_changed, with the policy in force now beside the one it was raised under. Nothing to close
// (a concurrent writer moved it first) is ErrAlreadyDecided.
func refusePolicyStaleTx(ctx context.Context, tx pgx.Tx, id, runID uuid.UUID, mcp string) (types.ApprovalRequest, error) {
	closed, ok, err := closePolicyStaleTx(ctx, tx, id, mcp)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	if !ok {
		return types.ApprovalRequest{}, ErrAlreadyDecided
	}
	refusal := &types.ApprovalPolicyChangedError{
		RaisedGeneration: closed.PolicyGeneration, RaisedDigest: closed.PolicyDigest, MCPServer: mcp,
	}
	if mcp != "" {
		err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT policy_digest FROM run_mcp_sandboxes
			WHERE run_id = $1 AND server_key = $2 ORDER BY ordinal LIMIT 1), '')`, runID, mcp).Scan(&refusal.CurrentDigest)
		if err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: read the MCP server's policy: %w", err)
		}
	} else {
		st, found, rerr := runPolicyState(ctx, tx, runID, "")
		if rerr != nil {
			return types.ApprovalRequest{}, rerr
		}
		if found {
			refusal.CurrentGeneration, refusal.CurrentDigest = st.CurrentGeneration(), st.Digest
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: commit an approval's policy close: %w", err)
	}
	return closed, refusal
}

// ReconcilePolicyStale is the poll's close: the raiser's gate under its lock (its error is returned, so a
// raiser that fails it answers 503), the row FOR UPDATE, then the close. Only a row of the raiser's own
// subject can close. true means it closed the row, which is returned; false returns the row as read under the
// lock, still open (an abandon made it current again, or it is no longer PENDING).
func (s PG) ReconcilePolicyStale(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: begin approval policy close tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stamp, err := raiseStampTx(ctx, tx, runID, kind)
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	row, err := scanApproval(tx.QueryRow(ctx, `SELECT `+approvalCols+` FROM approvals
		WHERE id = $1 AND run_id = $2 AND kind = $3 FOR UPDATE`, id, runID, string(kind)))
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	closed, ok, err := closePolicyStaleTx(ctx, tx, id, stamp.MCPServer)
	if err != nil {
		return types.ApprovalRequest{}, false, err
	}
	if !ok {
		return row, false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("store: commit an approval's policy close: %w", err)
	}
	return closed, true, nil
}
