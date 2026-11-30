// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errNoRow is returned by Querier.QueryRow.Scan when no row matched (pgxAdapter translates pgx.ErrNoRows into it, dependency-light).
var errNoRow = errors.New("broker: no row")

// loadGrant reads a grant's spec and run id (no lock; routing pre-check only).
func (b *Broker) loadGrant(ctx context.Context, grantID uuid.UUID) (types.GrantSpec, uuid.UUID, error) {
	tx, err := b.db.BeginReadCommitted(ctx)
	if err != nil {
		return types.GrantSpec{}, uuid.Nil, fmt.Errorf("broker: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var specRaw []byte
	var runID uuid.UUID
	err = tx.QueryRow(ctx,
		`SELECT run_id, spec FROM credential_grants WHERE id = $1`, grantID).
		Scan(&runID, &specRaw)
	if err != nil {
		if errors.Is(err, errNoRow) {
			return types.GrantSpec{}, uuid.Nil, ErrGrantNotFound
		}
		return types.GrantSpec{}, uuid.Nil, fmt.Errorf("broker: load grant: %w", err)
	}
	var spec types.GrantSpec
	if err := json.Unmarshal(specRaw, &spec); err != nil {
		return types.GrantSpec{}, uuid.Nil, fmt.Errorf("broker: decode grant spec: %w", err)
	}
	return spec, runID, nil
}

// selectLiveCredentialApproval is ensureApproval's ONE lookup spelling (newest non-EXPIRED approval,
// skipping a close for a changed policy). The columns after the scope fields are: whether the row's stamp is
// current, its subject's MCP key, whether it is wholly unstamped (a row raised before the stamp existed), and its
// raw decision scope.
// The skipped close is the system's alone (no person can write that triple), so an older DENIED row it hides
// reads as denied again.
const selectLiveCredentialApproval = liveCredentialApprovalSelect + liveCredentialApprovalOrder

const liveCredentialApprovalSelect = `
	SELECT id, state, requested_scope, minted_jti, reason,
	       approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server),
	       policy_mcp_server,
	       (policy_generation = 0 AND policy_digest = '' AND policy_mcp_server = ''),
	       decision_scope
	  FROM approvals
	 WHERE ` + liveCredentialApprovalWhere

// liveCredentialApprovalWhere is the live-approval predicate shared by the lookup and the history read.
const liveCredentialApprovalWhere = `grant_id = $1 AND kind = 'credential' AND state <> 'EXPIRED'
	   AND NOT (state = 'CANCELLED' AND decided_by = 'system' AND reason = 'policy_changed')`

// maxStaleHistory bounds the stale approvals of one grant a single close ends, and so the cancel rows one transaction
// prepares and writes. A run that piles up more than this on one grant is pathological (each is a decided lease or an
// unanswered request the run kept asking past a policy change). The raise then ends the newest maxStaleHistory of them
// with their prepared cancels, commits, and answers errStaleHistoryContinues, a fail-closed answer that is retryable: the
// next raise continues with the rest, and raises a replacement once none is left.
const maxStaleHistory = 64

// errStaleHistoryContinues is the answer of a raise that ended maxStaleHistory stale approvals and found more behind them.
// It is types.ErrApprovalPolicyUnknown, as any raise the policy has outrun is, and asking again makes progress.
var errStaleHistoryContinues = fmt.Errorf("broker: stale approvals of the grant were ended and more remain; ask again: %w", types.ErrApprovalPolicyUnknown)

// selectLiveCredentialApprovals reads the grant's live approvals, newest first, as one JSON array of the columns of
// selectLiveCredentialApproval: the history a close would walk, without a lock. It reads one row past maxStaleHistory. Equal requested_at orders by id, as the single lookup does.
const selectLiveCredentialApprovals = `
	SELECT COALESCE(json_agg(t ORDER BY t.requested_at DESC, t.id DESC), '[]'::json)::text FROM (
	  SELECT id, state, requested_scope, minted_jti, reason,
	         approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server) AS is_current,
	         policy_mcp_server AS mcp,
	         (policy_generation = 0 AND policy_digest = '' AND policy_mcp_server = '') AS unstamped,
	         decision_scope, requested_at
	    FROM approvals
	   WHERE ` + liveCredentialApprovalWhere + `
	   ORDER BY requested_at DESC, id DESC
	   LIMIT 65) t`

// closeStaleCredentialHistory is closeStaleCredentialApproval for a set: it cancels, in one statement, the named ($3)
// approvals of the grant ($1) that are still PENDING, or run-scoped APPROVED, and whose stamp is no longer current,
// and answers the ids it cancelled. $2 is the raiser's subject: the rows of its own MCP key, and wholly unstamped
// ones, which have no subject of their own. It runs under the subject's lock, so the stale test is judged as the
// single close judges it, and it changes nothing of a row another writer moved first.
const closeStaleCredentialHistory = `WITH c AS (
	UPDATE approvals SET state = 'CANCELLED', decided_at = now(), decided_by = 'system', reason = 'policy_changed'
	 WHERE grant_id = $1 AND kind = 'credential' AND id::text = ANY($3::text[])
	   AND (state = 'PENDING' OR (state = 'APPROVED' AND decision_scope = 'run'))
	   AND (policy_mcp_server = $2 OR (policy_generation = 0 AND policy_digest = '' AND policy_mcp_server = ''))
	   AND NOT approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server)
	 RETURNING id)
	SELECT COALESCE(array_agg(id::text), '{}') FROM c`

const liveCredentialApprovalOrder = `
	 ORDER BY requested_at DESC, id DESC
	 LIMIT 1`

// closeStaleCredentialApproval is the compare-and-set that cancels a PENDING row, or a run-scoped APPROVED one (a
// lease), whose stamp is no longer current, under the subject's lock the caller holds ($2 is the row's own
// subject: its MCP key, empty for the run's proxy). It changes nothing when another writer moved the row first.
const closeStaleCredentialApproval = `UPDATE approvals SET state = 'CANCELLED', decided_at = now(), decided_by = 'system', reason = 'policy_changed'
	 WHERE id = $1 AND (state = 'PENDING' OR (state = 'APPROVED' AND decision_scope = 'run')) AND policy_mcp_server = $2
	   AND NOT approval_policy_current(run_id, kind, policy_generation, policy_digest, policy_mcp_server)`

// mcpHoldsGrantSQL asks whether a sandbox of the run holds the grant: the sandboxes' stored grant ids are the
// trusted assignment of a grant to a server ($1 run, $2 server key or the empty string for any server of the run, $3 grant).
const mcpHoldsGrantSQL = `SELECT EXISTS (SELECT 1 FROM run_mcp_sandboxes
	 WHERE run_id = $1 AND ($2::text = '' OR server_key = $2) AND $3::uuid = ANY(grant_ids))`

// maxRaiseAttempts bounds ensureApproval's re-read loop. A raise normally needs three passes (read, close, raise).
const maxRaiseAttempts = 6

// liveApproval is the newest live credential approval of a grant and what the broker needs to judge it.
type liveApproval struct {
	ap        types.ApprovalRequest
	current   bool   // its stamp is the policy in force
	mcp       string // the MCP key of its subject, empty for the run's proxy
	unstamped bool   // raised before the stamp existed: no generation, digest or key
	// decisionScope is approvals.decision_scope AS STORED, never Normalize()d (see leaseCoversRemint).
	decisionScope types.ApprovalScope
}

// endedLease reports whether the row is a git_pat lease (an APPROVED, run-scoped decision of this grant's own
// scope) whose stamp is no longer current. It has ended, minted or not, and is closed and asked again.
func (l liveApproval) endedLease(spec types.GrantSpec) bool {
	return !l.current && spec.Kind == types.GrantGitPAT && l.ap.State == types.ApprovalApproved &&
		l.decisionScope == types.ScopeRun && jsonScopeEqual(l.ap.RequestedScope, spec.Scope)
}

// namesAnotherSubject reports whether the row is an answer for a subject other than the raiser's: an APPROVED row
// or a PENDING one current for its stamp, carrying a stamp whose subject key is not the raiser's.
func (l liveApproval) namesAnotherSubject(stamp types.ApprovalPolicyStamp) bool {
	answers := l.ap.State == types.ApprovalApproved || (l.ap.State == types.ApprovalPending && l.current)
	return answers && !l.unstamped && l.mcp != stamp.MCPServer
}

// readLiveCredentialApproval runs selectLiveCredentialApproval; found is false when the grant has no live row.
func readLiveCredentialApproval(ctx context.Context, tx Tx, grantID, runID uuid.UUID) (live liveApproval, found bool, err error) {
	ap := &live.ap
	err = tx.QueryRow(ctx, selectLiveCredentialApproval, grantID).
		Scan(&ap.ID, &ap.State, &ap.RequestedScope, &ap.MintedJTI, &ap.Reason, &live.current, &live.mcp, &live.unstamped, &live.decisionScope)
	if errors.Is(err, errNoRow) {
		return liveApproval{}, false, nil
	}
	ap.RunID = runID
	ap.GrantID = &grantID
	ap.Kind = types.ApprovalCredential
	return live, err == nil, err
}

// checkGrantSubject proves that the raiser is the grant's subject: the MCP server whose sandbox rows hold the
// grant (run_mcp_sandboxes.grant_ids, fixed when the sandbox row is inserted, before dispatch), or the run's
// proxy when no sandbox of the run holds it. Any other raiser gets types.ErrApprovalPolicyUnknown. It runs
// before every positive answer and every raise: no row, no mint and no single-use burn for the wrong subject.
func checkGrantSubject(ctx context.Context, tx Tx, stamp types.ApprovalPolicyStamp, grantID, runID uuid.UUID) error {
	var held bool
	if err := tx.QueryRow(ctx, mcpHoldsGrantSQL, runID, stamp.MCPServer, grantID).Scan(&held); err != nil {
		return fmt.Errorf("broker: read the MCP sandboxes' grants: %w", err)
	}
	if held != (stamp.MCPServer != "") { // an MCP raiser needs its server to hold it; the run's proxy needs none to
		return types.ErrApprovalPolicyUnknown
	}
	return nil
}

// closeStaleCredential closes a PENDING row raised under an earlier policy, when the raiser may. A row of the
// raiser's own subject is the raiser's to close, and so is a wholly unstamped row, which has no subject of its
// own: the caller has proved the raiser is the grant's subject (checkGrantSubject). Any other row belongs to
// another subject: the raiser cannot name it, so nothing is closed and nothing is returned
// (types.ErrApprovalPolicyUnknown). It answers the row when it closed it, and nothing when another writer moved
// the row first; the caller re-reads it.
func closeStaleCredential(ctx context.Context, tx Tx, live liveApproval, stamp types.ApprovalPolicyStamp) ([]types.ApprovalRequest, error) {
	if !live.unstamped && live.mcp != stamp.MCPServer {
		return nil, types.ErrApprovalPolicyUnknown
	}
	n, err := tx.Exec(ctx, closeStaleCredentialApproval, live.ap.ID, live.mcp)
	if err != nil {
		return nil, fmt.Errorf("broker: close the stale approval: %w", err)
	}
	if n == 0 {
		return nil, nil
	}
	return []types.ApprovalRequest{live.ap}, nil
}

// proveSubjectAndEndHistory is checkGrantSubject, then closeStaleHistory: the history is ended only for a raiser proved
// to be the grant's subject.
func proveSubjectAndEndHistory(ctx context.Context, tx Tx, stamp types.ApprovalPolicyStamp, grantID, runID uuid.UUID, spec types.GrantSpec, h *staleHistory) ([]types.ApprovalRequest, bool, error) {
	if err := checkGrantSubject(ctx, tx, stamp, grantID, runID); err != nil {
		return nil, false, err
	}
	return closeStaleHistory(ctx, tx, grantID, runID, spec, stamp.MCPServer, h)
}

// ensureApproval finds the credential approval for a grant or creates a
// PENDING one (requested_scope = the grant spec scope), via the partial
// unique index approvals_pending_credential_uniq (racing SELECT-then-INSERT,
// ON CONFLICT DO NOTHING). EXPIRED rows are skipped so
// a swept approval re-raises as fresh PENDING; DENIED/CANCELLED are terminal
// and stay mapped to ErrApprovalDenied, except a close for a changed policy,
// which is skipped like an expired row.
//
// A PENDING row raised under an earlier policy is closed and raised again under the policy now in force, and so
// is a git_pat lease (an APPROVED, run-scoped decision of this grant's scope) whose stamp is no longer current,
// minted or not (endedLease); the close and its approval.cancel row commit together. The whole stale history of the grant, found
// before the transaction (staleHistory), is ended in one statement once the raiser is proved the grant's subject, so a
// long history costs no passes; the passes below only meet another writer. The read takes no row lock, so the close is a compare-and-set and every change of the row is judged again: after a
// close that changed nothing, after a close that did (an older denial may now be the newest row), and after the
// insert (a concurrent winner may hold the grant's one PENDING slot). A DENIED or CANCELLED row is returned as
// it stands to every raiser. Before any other answer, and before any raise, the raiser must be the grant's
// subject (checkGrantSubject). An APPROVED row that is not an ended lease, or a PENDING one current for the
// raiser's own subject, is then returned as it stands, even after a generation change; a stale PENDING row the
// raiser may not close is never returned.
//
// Lock order: the run's notification budget lock, then the subject's rows (the
// gate), then approvals. A raiser the gate cannot name gets
// types.ErrApprovalPolicyUnknown and no row.
func (b *Broker) ensureApproval(ctx context.Context, grantID, runID uuid.UUID, spec types.GrantSpec) (types.ApprovalRequest, error) {
	hist, err := b.staleHistory(ctx, grantID, runID, spec)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	tx, err := b.db.BeginReadCommitted(ctx)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("broker: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	if notify.Enabled() { // the budget lock is re-entrant: insertPendingApproval takes it again
		if _, err := tx.Exec(ctx, notify.BudgetLockSQL, runID.String()); err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("broker: lock the run's notification budget: %w", err)
		}
	}
	stamp, err := raiseStampTx(ctx, tx, runID)
	if err != nil {
		return types.ApprovalRequest{}, err
	}

	var closed []types.ApprovalRequest // rows this call closed: one approval.cancel row each, committed with the close
	var afterCommit []func(context.Context)
	subjectProved := false
	var then error // what finish answers after the commit, when the commit is not the whole answer
	finish := func(ap types.ApprovalRequest) (types.ApprovalRequest, error) {
		events, err := commitRaise(ctx, tx, closed, afterCommit, hist)
		if err != nil {
			return types.ApprovalRequest{}, err
		}
		committed = true
		b.emitSIEM(ctx, events)
		return ap, then
	}
	for range maxRaiseAttempts {
		live, found, err := readLiveCredentialApproval(ctx, tx, grantID, runID)
		if err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("broker: select approval: %w", err)
		}
		if found && (live.ap.State == types.ApprovalDenied || live.ap.State == types.ApprovalCancelled) {
			return finish(live.ap) // a refusal is decisive for every raiser
		}
		if !subjectProved {
			// The raiser is proved the grant's subject, and only then is the stale history ended, in one step; the
			// passes after it only meet contention.
			ended, more, err := proveSubjectAndEndHistory(ctx, tx, stamp, grantID, runID, spec, hist)
			if err != nil {
				return types.ApprovalRequest{}, err
			}
			subjectProved = true
			if closed = append(closed, ended...); more {
				then = errStaleHistoryContinues // a long history ends a batch at a time: commit this one, ask again
				return finish(types.ApprovalRequest{})
			}
			if len(ended) > 0 {
				continue
			}
		}
		switch {
		case found && live.namesAnotherSubject(stamp):
			// A stamped approval, or a hold current for its own subject, names that subject: its id, and a
			// mint of it, are not another subject's. A wholly unstamped APPROVED row has no subject on it, and
			// the grant proof above stands for it. A same-subject row of an older digest still passes.
			return types.ApprovalRequest{}, types.ErrApprovalPolicyUnknown
		case found && ((live.ap.State != types.ApprovalPending && !live.endedLease(spec)) || live.current):
			return finish(live.ap)
		case found:
			ended, err := closeStaleCredential(ctx, tx, live, stamp)
			if err != nil {
				return types.ApprovalRequest{}, err
			}
			closed = append(closed, ended...)
		default:
			// PENDING insert; a concurrent double-insert loses via DO NOTHING, and the next read judges the winner.
			after, err := insertPendingApproval(ctx, tx, uuid.New(), runID, grantID, []byte(spec.Scope), stamp)
			if err != nil {
				return types.ApprovalRequest{}, err
			}
			afterCommit = append(afterCommit, after)
		}
	}
	return types.ApprovalRequest{}, fmt.Errorf("broker: the credential approval of grant %s kept changing under the raise", grantID)
}

// commitRaise commits the raise: the rows it closed with their approval.cancel rows (the close and its audit rows commit
// together), then the work that follows a commit. It answers the audit events as stored, for emitSIEM. A raise that wrote
// nothing only ends its read.
func commitRaise(ctx context.Context, tx Tx, closed []types.ApprovalRequest, afterCommit []func(context.Context), hist *staleHistory) ([]types.AuditEvent, error) {
	if len(closed) == 0 && len(afterCommit) == 0 {
		_ = tx.Commit(ctx)
		return nil, nil
	}
	events, err := insertPolicyCancels(ctx, tx, closed, hist)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("broker: commit approval: %w", err)
	}
	for _, f := range afterCommit {
		f(ctx)
	}
	return events, nil
}

// staleHistory is what a close of one grant's live approvals would end, found before its transaction: the rows, newest
// first, and, when the broker has a prepare func, their approval.cancel events prepared under the run's policy stamp
// datum, by approval id.
type staleHistory struct {
	rows     []types.ApprovalRequest
	events   map[uuid.UUID]types.AuditEvent
	datum    string
	prepared bool
}

// runPolicyDatum is the policy stamp (policy_digest and policy_generation, as stampPolicyDigestTx writes them) the
// run's rows carry on q now, as a JSON object.
func runPolicyDatum(ctx context.Context, q Querier, runID uuid.UUID) (string, error) {
	data, err := stampPolicyDigestTx(ctx, q, types.AuditEvent{RunID: &runID, Data: json.RawMessage(`{}`)})
	return string(data), err
}

// staleHistory walks the grant's live approvals newest first in one read, without a lock, as the close walks them:
// every policy-stale PENDING row and ended lease, up to the first row it would stop at (a current row, a refusal, an
// answer). With a prepare func it then builds and prepares, outside any transaction, each one's approval.cancel
// event: id, action and data (run identity, policy stamp) fixed before the call and inserted unchanged. The read tx
// is over before the prepare func reads the database on its own connections. A row that is not closed after all costs
// nothing: its event is dropped. At most maxStaleHistory rows are taken, the newest, the rest left for the next raise. A
// prepare error is types.ErrApprovalPolicyUnknown, with nothing closed.
func (b *Broker) staleHistory(ctx context.Context, grantID, runID uuid.UUID, spec types.GrantSpec) (*staleHistory, error) {
	tx, err := b.db.BeginReadCommitted(ctx)
	if err != nil {
		return nil, fmt.Errorf("broker: begin tx: %w", err)
	}
	h := &staleHistory{prepared: b.prepare != nil}
	h.rows, _, err = stalePrefix(ctx, tx, grantID, runID, spec)
	if err == nil && len(h.rows) > 0 && h.prepared {
		h.datum, err = runPolicyDatum(ctx, tx, runID)
	}
	_ = tx.Rollback(ctx) // read-only: no connection is held across the prepare
	if err != nil {
		return nil, err
	}
	if !h.prepared || len(h.rows) == 0 {
		return h, nil
	}
	var stamp struct {
		Digest     string `json:"policy_digest"`
		Generation int    `json:"policy_generation"`
	}
	if json.Unmarshal([]byte(h.datum), &stamp) != nil {
		return nil, fmt.Errorf("broker: read the policy stamp of the cancel rows: %w", types.ErrApprovalPolicyUnknown)
	}
	h.events = make(map[uuid.UUID]types.AuditEvent, len(h.rows))
	for _, ap := range h.rows {
		ev := policyCancelEvent(ctx, ap)
		if id, ok := audit.RunIdentityFrom(ctx); ok {
			ev.Data = audit.StampRunIdentity(ev.Data, id)
		}
		ev.Data = audit.StampPolicy(ev.Data, types.PolicyStamp{Digest: stamp.Digest, Generation: stamp.Generation})
		out, perr := b.prepare(ctx, ev)
		if perr != nil || out.ID != ev.ID || out.Action != ev.Action {
			return nil, fmt.Errorf("%w: prepare the approval.cancel row: %v", types.ErrApprovalPolicyUnknown, perr)
		}
		h.events[ap.ID] = out
	}
	return h, nil
}

// stalePrefix reads the grant's live approvals newest first (selectLiveCredentialApprovals) and answers the
// policy-stale PENDING rows and ended leases ahead of the first row a close stops at (a current row, a refusal, an
// answer): the rows a close may end, in the order it meets them, at most maxStaleHistory of them. more reports that
// further stale rows follow the ones answered. Rows behind the stopper are never in it: they stay as they are.
func stalePrefix(ctx context.Context, q Querier, grantID, runID uuid.UUID, spec types.GrantSpec) (rows []types.ApprovalRequest, more bool, err error) {
	var raw string
	if err := q.QueryRow(ctx, selectLiveCredentialApprovals, grantID).Scan(&raw); err != nil {
		return nil, false, fmt.Errorf("broker: read the approvals to prepare their cancel rows: %w", err)
	}
	var live []struct {
		ID             uuid.UUID           `json:"id"`
		State          types.ApprovalState `json:"state"`
		RequestedScope json.RawMessage     `json:"requested_scope"`
		MintedJTI      string              `json:"minted_jti"`
		Reason         string              `json:"reason"`
		Current        bool                `json:"is_current"`
		MCP            string              `json:"mcp"`
		Unstamped      bool                `json:"unstamped"`
		DecisionScope  types.ApprovalScope `json:"decision_scope"`
	}
	if err := json.Unmarshal([]byte(raw), &live); err != nil {
		return nil, false, fmt.Errorf("broker: decode the approvals to prepare their cancel rows: %w", err)
	}
	for _, r := range live {
		l := liveApproval{current: r.Current, mcp: r.MCP, unstamped: r.Unstamped, decisionScope: r.DecisionScope}
		l.ap = types.ApprovalRequest{ID: r.ID, State: r.State, RequestedScope: r.RequestedScope, MintedJTI: r.MintedJTI, Reason: r.Reason,
			RunID: runID, GrantID: &grantID, Kind: types.ApprovalCredential}
		if l.current || (l.ap.State != types.ApprovalPending && !l.endedLease(spec)) {
			return rows, false, nil // the first row the close stops at: it and everything behind it stay as they are
		}
		if len(rows) == maxStaleHistory {
			return rows, true, nil
		}
		rows = append(rows, l.ap)
	}
	return rows, false, nil
}

// closeStaleHistory ends, in one statement, the stale rows of the history staleHistory prepared, judged again under
// the lock the caller holds: the rows are read afresh and only the prefix ahead of the first row a close stops at is
// closed, so a stopper that arrived since (a newer current row, or an older row turned current) keeps everything
// behind it as it was. A stale row now in that prefix with no prepared event is errCancelUnprepared, before anything is
// closed. It answers the rows it ended (newest first) and whether more stale rows remain behind them. The subject rule
// is the single close's own: the raiser's MCP key, or an unstamped row. If any row of the prefix is not ended (lost to
// another writer, or another subject's) nothing past it may be: that is errCloseMoved, and the transaction rolls back.
func closeStaleHistory(ctx context.Context, tx Tx, grantID, runID uuid.UUID, spec types.GrantSpec, mcp string, h *staleHistory) ([]types.ApprovalRequest, bool, error) {
	if len(h.rows) == 0 {
		return nil, false, nil
	}
	rows, more, err := stalePrefix(ctx, tx, grantID, runID, spec)
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	ids := make([]string, len(rows))
	for i, ap := range rows {
		if _, ok := h.events[ap.ID]; h.prepared && !ok {
			return nil, false, errCancelUnprepared
		}
		ids[i] = ap.ID.String()
	}
	var got []string
	if err := tx.QueryRow(ctx, closeStaleCredentialHistory, grantID, mcp, ids).Scan(&got); err != nil {
		return nil, false, fmt.Errorf("broker: close the stale approvals: %w", err)
	}
	// Every row of the prefix must have been ended. A row the statement skipped (another writer moved it first, or it is
	// another subject's) is a stopper no later than itself, and rows behind it must not be ended past it: nothing is
	// committed, and the one retry reads the history afresh.
	for _, ap := range rows {
		if !slices.Contains(got, ap.ID.String()) {
			return nil, false, errCloseMoved
		}
	}
	return rows, more, nil
}

// errCloseMoved ends a close in which a row of the prefix was not ended as read: its writer won, or its subject is not the
// raiser's. It is errCancelUnprepared, so the transaction rolls back and MintForGrant reads again once.
var errCloseMoved = fmt.Errorf("broker: a stale approval moved before the close reached it: %w", errCancelUnprepared)

// errCancelUnprepared ends a close whose approval.cancel rows were not all prepared for what the transaction found: a
// row it closed has no prepared event, or the run's policy stamp is no longer the one they were prepared under.
// Nothing is written or sent. MintForGrant asks again once, and a second time it is an unknown policy.
var errCancelUnprepared = fmt.Errorf("broker: the approval.cancel row was not prepared for this close: %w", types.ErrApprovalPolicyUnknown)

// insertPolicyCancels writes the approval.cancel row of each closed credential approval on tx, so a row that cannot
// be written rolls the close back with it. It answers the events as stored (policy stamp and chain hashes), for
// emitSIEM after the commit. With prepared events, every closed row must have one, made under the policy stamp the
// run holds now (else errCancelUnprepared), and each is inserted unchanged; events of rows nobody closed here are
// dropped. Without, the row carries the run's workload only.
func insertPolicyCancels(ctx context.Context, tx Tx, closed []types.ApprovalRequest, h *staleHistory) ([]types.AuditEvent, error) {
	events := make([]types.AuditEvent, 0, len(closed))
	datumRead := false
	for _, c := range closed {
		var stored types.AuditEvent
		var err error
		if h.prepared {
			pe, ok := h.events[c.ID]
			if !ok {
				return nil, errCancelUnprepared
			}
			if !datumRead {
				datum, derr := runPolicyDatum(ctx, tx, c.RunID)
				if derr != nil {
					return nil, derr
				}
				if datum != h.datum {
					return nil, errCancelUnprepared
				}
				datumRead = true
			}
			stored, err = appendAuditEventTx(ctx, tx, pe)
		} else {
			ev := policyCancelEvent(ctx, c)
			// Only the workload, as on a mint row: with no prepare func nothing here can seal an owner or sponsor.
			if id, ok := audit.RunIdentityFrom(ctx); ok {
				ev.Data = audit.StampRunIdentity(ev.Data, audit.RunIdentity{Workload: id.Workload})
			}
			stored, err = insertStoredAuditEventTx(ctx, tx, ev)
		}
		if err != nil {
			return nil, err
		}
		events = append(events, stored)
	}
	return events, nil
}

// emitSIEM fans committed events out to the SIEM sinks, best effort, the primary store not written again. The
// credential is not at stake, but a client hanging up must not cost the record, so the context is detached.
func (b *Broker) emitSIEM(ctx context.Context, events []types.AuditEvent) {
	if b.siem == nil {
		return
	}
	for _, ev := range events {
		_ = b.siem.Emit(context.WithoutCancel(ctx), ev)
	}
}

// policyCancelEvent is the one approval.cancel row of a credential approval closed for a changed policy, in
// CancelForRun's shape. ensureApproval writes it in the close's own transaction and sends its SIEM copy after
// the commit.
func policyCancelEvent(ctx context.Context, ap types.ApprovalRequest) types.AuditEvent {
	data, _ := json.Marshal(map[string]any{
		"approval_id": ap.ID.String(),
		"run_id":      ap.RunID.String(),
		"reason":      "policy_changed",
		"count":       1,
		"by_kind":     map[string]int{string(types.ApprovalCredential): 1},
	})
	return types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &ap.RunID,
		ActorType: types.ActorSystem,
		Actor:     "wardyn/approval-cancel",
		Action:    "approval.cancel",
		Target:    ap.RunID.String(),
		Outcome:   "success",
		Data:      audit.StampMCPSandbox(ctx, data),
	}
}

// insertCredentialApproval is the broker's one approvals INSERT. A concurrent double-insert loses via
// DO NOTHING, which is also what makes the loser enqueue no notification. It names the raiser's policy stamp.
const insertCredentialApproval = `INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state, policy_generation, policy_digest, policy_mcp_server)
	 VALUES ($1, $2, $3, 'credential', $4, 'PENDING', $5, $6, $7)
	 ON CONFLICT (grant_id) WHERE kind = 'credential' AND state = 'PENDING' DO NOTHING`

// insertPendingApproval inserts the PENDING approval, stamped, and, when approval notifications are configured,
// its outbox rows in the SAME statement (a CTE over the inserted row), so a lost race inserts neither.
// The returned func records a budget suppression and must run after the transaction commits.
func insertPendingApproval(ctx context.Context, tx Tx, id, runID, grantID uuid.UUID, scope []byte, stamp types.ApprovalPolicyStamp) (func(context.Context), error) {
	var profileID *uuid.UUID
	if notify.Enabled() {
		if _, err := tx.Exec(ctx, notify.BudgetLockSQL, runID.String()); err != nil {
			return nil, fmt.Errorf("broker: lock the run's notification budget: %w", err)
		}
		// Same transaction as the insert: a concurrent profile change cannot route this approval by stale data.
		if err := tx.QueryRow(ctx, notify.UnitSQL, runID).Scan(&profileID); err != nil && !errors.Is(err, errNoRow) {
			return nil, fmt.Errorf("broker: read run profile: %w", err)
		}
	}
	enq := notify.NewEnqueue(types.ApprovalCredential, profileID)
	insertArgs := []any{id, runID, grantID, scope, stamp.Generation, stamp.Digest, stamp.MCPServer}
	if !enq.On() {
		if _, err := tx.Exec(ctx, insertCredentialApproval, insertArgs...); err != nil {
			return nil, fmt.Errorf("broker: insert approval: %w", err)
		}
		return func(context.Context) {}, nil
	}
	var raised, queued int64
	args := append(insertArgs, enq.Args()...)
	err := tx.QueryRow(ctx,
		`WITH ins AS (`+insertCredentialApproval+` RETURNING id, run_id, requested_at)`+enq.Tail(len(insertArgs)+1), args...).
		Scan(&raised, &queued)
	if err != nil {
		return nil, fmt.Errorf("broker: insert approval: %w", err)
	}
	return func(ctx context.Context) { enq.Done(ctx, id, runID, raised, queued) }, nil
}

// raiseStampTx is the credential raise's gate (the store's raise gate, for the broker: it does not import
// internal/store). It names the policy the raiser enforces from the request context, never from a body, and takes
// the subject's row lock `FOR SHARE`, in the locking statement itself:
//   - ctx carries an MCP sandbox key: that server's rows must all be ready, with one non-empty digest, and the
//     presenting token must be the row's own current jti. The stamp is (0, that digest, key). The key is read
//     first, as the MCP door always sets the run's claims too.
//   - ctx carries a run token of this run: the run's proxy must enforce the current generation now
//     (types.RunPolicyState.EnforcesCurrent). The stamp is (current generation, its digest, "").
//   - anything else is types.ErrApprovalPolicyUnknown, and nothing is written.
func raiseStampTx(ctx context.Context, tx Querier, runID uuid.UUID) (types.ApprovalPolicyStamp, error) {
	jti, fromProxy, _ := audit.PolicyTokenOf(ctx, runID)
	if key := audit.MCPSandboxOf(ctx); key != "" {
		if !fromProxy || jti == "" {
			return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
		}
		return mcpRaiseStampTx(ctx, tx, runID, key, jti)
	}
	if !fromProxy {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	var st types.RunPolicyState
	var gens []byte
	var tok, prev string
	err := tx.QueryRow(ctx, `SELECT policy_digest, policy_generations, COALESCE(token_jti, ''), COALESCE(token_prev_jti, '')
		FROM agent_runs WHERE id = $1 FOR SHARE`, runID).Scan(&st.Digest, &gens, &tok, &prev)
	switch {
	case errors.Is(err, errNoRow):
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	case err != nil:
		return types.ApprovalPolicyStamp{}, fmt.Errorf("broker: read run policy: %w", err)
	}
	if err := json.Unmarshal(gens, &st.Generations); err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("broker: read run policy generations: %w", err)
	}
	for _, id := range []string{tok, prev} {
		if id != "" {
			st.LiveTokenIDs = append(st.LiveTokenIDs, id)
		}
	}
	// The start reads take no lock: ReportProxyStart locks the start row, then the run row, so an unlocked
	// read here cannot close a cycle with it.
	gen := st.CurrentGeneration()
	var cur string
	switch err := tx.QueryRow(ctx, `SELECT state FROM run_proxy_starts WHERE run_id = $1 AND generation = $2`, runID, gen).Scan(&cur); {
	case errors.Is(err, errNoRow):
		cur = ""
	case err != nil:
		return types.ApprovalPolicyStamp{}, fmt.Errorf("broker: read the proxy start: %w", err)
	}
	var anyStart bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_proxy_starts WHERE run_id = $1)`, runID).Scan(&anyStart); err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("broker: read the proxy starts: %w", err)
	}
	if !st.EnforcesCurrent(jti, types.ProxyStartState(cur), anyStart) {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	return types.ApprovalPolicyStamp{Generation: gen, Digest: st.Stamp(false, "").Digest}, nil
}

// mcpRaiseStampTx is raiseStampTx's MCP arm: one statement locks the server's sandbox rows FOR SHARE and
// summarises them. The presenting jti must be the row's own cp_token_jti; the previous one is an old instance.
func mcpRaiseStampTx(ctx context.Context, tx Querier, runID uuid.UUID, key, jti string) (types.ApprovalPolicyStamp, error) {
	var rows int
	var ready, ownJTI bool
	var lo, hi string
	err := tx.QueryRow(ctx, `WITH m AS (
			SELECT state, policy_digest, cp_token_jti FROM run_mcp_sandboxes WHERE run_id = $1 AND server_key = $2 FOR SHARE)
		SELECT count(*), COALESCE(bool_and(state = 'ready'), false), COALESCE(min(policy_digest), ''), COALESCE(max(policy_digest), ''),
		       COALESCE(bool_and(cp_token_jti = $3), false)
		  FROM m`, runID, key, jti).Scan(&rows, &ready, &lo, &hi, &ownJTI)
	if err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("broker: read the MCP sandbox: %w", err)
	}
	if rows == 0 || !ready || !ownJTI || lo == "" || lo != hi {
		return types.ApprovalPolicyStamp{}, types.ErrApprovalPolicyUnknown
	}
	return types.ApprovalPolicyStamp{Digest: lo, MCPServer: key}, nil
}

// selectGrantApprovalForUpdate is the authoritative read inside the mint tx:
// FOR UPDATE-locks the grant row LEFT-joined to its credential approval
// (narrowed to approvalHint if non-Nil), so auto-mint and the gated path share one query.
func selectGrantApprovalForUpdate(ctx context.Context, tx Tx, grantID, approvalHint uuid.UUID) (grantApprovalRow, error) {
	var (
		r         grantApprovalRow
		specRaw   []byte
		apID      *uuid.UUID
		apRunID   *uuid.UUID
		apState   *string
		reqScope  []byte
		mintedJTI *string
		decScope  *string
		policyMCP *string
		current   *bool
		closed    *bool
	)
	// FOR UPDATE OF g locks only the grant row (Postgres forbids locking the
	// nullable side of an outer join); single-use instead relies on the
	// rows-affected check on broker.mint's conditional minted_jti UPDATE.
	const q = `
		SELECT g.id, g.run_id, g.spec,
		       a.id, a.run_id, a.state, a.requested_scope, a.minted_jti, a.decision_scope,
		       a.policy_mcp_server,
		       approval_policy_current(a.run_id, a.kind, a.policy_generation, a.policy_digest, a.policy_mcp_server),
		       (a.state = 'CANCELLED' AND a.decided_by = 'system' AND a.reason = 'policy_changed')
		  FROM credential_grants g
		  LEFT JOIN approvals a
		         ON a.grant_id = g.id
		        AND a.kind = 'credential'
		        AND ($2::uuid IS NULL OR a.id = $2::uuid)
		 WHERE g.id = $1
		 ORDER BY a.requested_at DESC NULLS LAST
		 LIMIT 1
		 FOR UPDATE OF g`
	var hint any
	if approvalHint == uuid.Nil {
		hint = nil
	} else {
		hint = approvalHint
	}
	err := tx.QueryRow(ctx, q, grantID, hint).
		Scan(&r.grantID, &r.grantRunID, &specRaw, &apID, &apRunID, &apState, &reqScope, &mintedJTI, &decScope, &policyMCP, &current, &closed)
	if err != nil {
		if errors.Is(err, errNoRow) {
			return grantApprovalRow{}, ErrGrantNotFound
		}
		return grantApprovalRow{}, fmt.Errorf("broker: select grant+approval for update: %w", err)
	}
	if err := json.Unmarshal(specRaw, &r.grantSpec); err != nil {
		return grantApprovalRow{}, fmt.Errorf("broker: decode grant spec: %w", err)
	}
	if apID != nil {
		r.hasApproval = true
		r.approvalID = *apID
		if apRunID != nil {
			r.approvalRunID = *apRunID
		}
		if apState != nil {
			r.approvalState = types.ApprovalState(*apState)
		}
		r.requestedScope = json.RawMessage(reqScope)
		if mintedJTI != nil {
			r.mintedJTI = *mintedJTI
		}
		// RAW, never Normalize()d — "" must stay "" through leaseCoversRemint.
		if decScope != nil {
			r.decisionScope = types.ApprovalScope(*decScope)
		}
		if policyMCP != nil {
			r.policyMCP = *policyMCP
		}
		r.policyCurrent = current != nil && *current
		r.policyClosed = closed != nil && *closed
	}
	return r, nil
}

// runRevoked reports whether the run has been revoked (Identity.RevokeRun
// inserts into identity_revocations), checked inside the mint tx so a
// durably-recorded revocation fails the mint (not full race-closed: a revoke
// committing after this read still yields one <=1h token). Matches ANY row, fail-closed.
func runRevoked(ctx context.Context, tx Tx, runID uuid.UUID) (bool, error) {
	var revoked bool
	err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM identity_revocations WHERE run_id = $1)`, runID).Scan(&revoked)
	if err != nil {
		return false, fmt.Errorf("broker: check revocation: %w", err)
	}
	return revoked, nil
}

// jsonScopeEqual reports whether two JSON scopes are semantically equal (key
// order/whitespace insensitive) — the no-widening check: minted must EXACTLY match approved.
func jsonScopeEqual(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	ca, err := canonicalJSON(a)
	if err != nil {
		return false
	}
	cb, err := canonicalJSON(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// canonicalJSON re-encodes JSON with sorted object keys so byte comparison is
// order-insensitive. encoding/json sorts map keys on marshal.
func canonicalJSON(raw json.RawMessage) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // preserve numeric form so 1 != 1.0 only if textually so
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}
