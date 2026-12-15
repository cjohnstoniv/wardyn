// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Governance changes (migration 0126): a governance write held for a second human. The store owns the
// parts that must be one transaction: proposing (expire a lapsed change at the same target, then
// insert) and deciding (lock the change row, require it pending and unexpired, run the target's apply,
// move the state, commit). It knows nothing about any target: the apply a caller hands DecideGovernanceChange
// is that target's own code, run on the decision transaction.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const governanceChangeCols = `id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
	proposed_by, proposed_by_email, proposed_at, expires_at, state, decided_by, decided_by_email, decided_at, reason, note_reason, note_ticket, required_approvals, require_security, drafted_with_session`

// governanceChangeColsRead is governanceChangeCols with an expired-but-unswept pending row reported as
// expired: a read computes expiry from expires_at, so no sweeper is needed for correctness.
const governanceChangeColsRead = `id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
	proposed_by, proposed_by_email, proposed_at, expires_at,
	CASE WHEN state = 'pending' AND expires_at <= now() THEN 'expired' ELSE state END,
	decided_by, decided_by_email, decided_at, reason, note_reason, note_ticket, required_approvals, require_security, drafted_with_session`

// MaxGovernanceChangeList bounds one list read; the newest changes come first. The store reads one
// row past it, so a caller can tell a list that was cut from one that ends exactly at the bound. The
// pending list is not bounded here: see ListGovernanceChanges.
const MaxGovernanceChangeList = 500

// ErrGovernanceChangePending is a proposal's refusal when a live change already holds the target: ID is
// that change.
type ErrGovernanceChangePending struct{ ID uuid.UUID }

func (e *ErrGovernanceChangePending) Error() string {
	return "store: a governance change is already pending for this target: " + e.ID.String()
}

// ErrGovernanceChangeNotPending is a decision's refusal when the change is no longer pending. State is
// what it is now; Lapsed is true when this very decision found it past expires_at and moved it to
// expired.
type ErrGovernanceChangeNotPending struct {
	State  string
	Lapsed bool
}

func (e *ErrGovernanceChangeNotPending) Error() string {
	return "store: governance change is not pending (" + e.State + ")"
}

// ErrGovernanceChangeStale is what a decision's apply returns when the target is no longer what the
// proposal reviewed. DecideGovernanceChange moves the change to stale and commits that, and returns
// this error.
var ErrGovernanceChangeStale = errors.New("store: the governance change is stale")

// ErrGovernanceApprovalRecorded is what a decision's function returns after it wrote an approval row and
// the change is to stay pending: DecideGovernanceChange commits the transaction without touching the change
// row and returns the change as it was locked with this error. The function's own writes (the approval row)
// are committed with it.
var ErrGovernanceApprovalRecorded = errors.New("store: an approval was recorded and the governance change stays pending")

// GovernanceDecision is what a decision records on the change row.
type GovernanceDecision struct {
	// To is types.GovernanceChangeApplied or types.GovernanceChangeRejected.
	To      string
	By      string
	ByEmail string
	Reason  string
}

// GovernanceDecideFunc runs inside the decision transaction with the change as it was locked. A nil
// error commits the decision; ErrGovernanceChangeStale commits the change as stale;
// ErrGovernanceApprovalRecorded commits what the function wrote and leaves the change pending; any other
// error rolls everything back, the change still pending.
type GovernanceDecideFunc func(q Querier, ch types.GovernanceChange) error

// ExpiredGovernanceChange is a lapsed change a proposal moved to expired: its id and its own target
// key, which differs from the proposal's when it was a create of the same name.
type ExpiredGovernanceChange struct {
	ID        uuid.UUID
	TargetKey string
}

// ProposeGovernanceChange stores ch as pending, expiring ttl from now on the database's clock. In the
// same transaction it first moves any lapsed pending change for the same target to expired (returned,
// for the audit rows), so a live one is the only thing the one-pending-per-target index
// can refuse: that is *ErrGovernanceChangePending naming it. A create, and an update that renames a
// profile, also hold the name they take (claimCreateName). A proposal that writes a user type as a subject
// holds that type's lock and needs it to exist (*ErrUserTypeSubjectUnknown), so a pending change never
// names a type DeleteUserType removed. A list source change holds the credential version it names, which must be
// staged or active (lockProposedListCredential).
func (s PG) ProposeGovernanceChange(ctx context.Context, ch types.GovernanceChange, ttl time.Duration) (types.GovernanceChange, []ExpiredGovernanceChange, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.GovernanceChange{}, nil, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	lapsedCreates, err := claimCreateName(ctx, tx, ch)
	if err != nil {
		return types.GovernanceChange{}, nil, err
	}
	rows, err := tx.Query(ctx, `
		UPDATE governance_changes SET state = 'expired', decided_at = now()
		WHERE target_kind = $1 AND target_key = $2 AND state = 'pending' AND expires_at <= now()
		RETURNING id, target_key`, ch.TargetKind, ch.TargetKey)
	if err != nil {
		return types.GovernanceChange{}, nil, fmt.Errorf("store: expire lapsed governance changes: %w", err)
	}
	expired, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ExpiredGovernanceChange])
	if err != nil {
		return types.GovernanceChange{}, nil, fmt.Errorf("store: expire lapsed governance changes: %w", err)
	}
	expired = append(expired, lapsedCreates...)
	// After the expiry above, whose row locks a decision may hold while it waits on the same type lock.
	if ch.Op != "delete" {
		if err := lockUserTypeSubjects(ctx, tx, proposalUserTypes(ch.Payload)); err != nil {
			return types.GovernanceChange{}, nil, err
		}
	}
	if err := lockProposedListCredential(ctx, tx, ch); err != nil {
		return types.GovernanceChange{}, nil, err
	}
	if ch.ID == uuid.Nil {
		ch.ID = uuid.New()
	}
	var note types.ChangeNote // a request carries its note from the start; every other proposal none
	if ch.Note != nil {
		note = *ch.Note
	}
	out, err := scanGovernanceChange(tx.QueryRow(ctx, `
		INSERT INTO governance_changes (id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
			proposed_by, proposed_by_email, expires_at, note_reason, note_ticket, required_approvals, require_security, drafted_with_session)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10, now() + $11::bigint * interval '1 microsecond', $12, $13, $14, $15, $16)
		RETURNING `+governanceChangeCols,
		ch.ID, ch.TargetKind, ch.Op, ch.TargetKey, ch.Payload, ch.Diff, ch.BaseHash, ch.DeploymentHash,
		ch.ProposedBy, ch.ProposedByEmail, ttl.Microseconds(), note.Reason, note.Ticket, max(ch.RequiredApprovals, 1), ch.RequireSecurity, ch.DraftedWithSession))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			// Give the failed transaction's connection back before pendingRefusal asks the pool for one.
			db.Rollback(ctx, tx) // the transaction has already failed
			return types.GovernanceChange{}, nil, s.pendingRefusal(ctx, ch)
		}
		return types.GovernanceChange{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.GovernanceChange{}, nil, err
	}
	return out, expired, nil
}

// proposalUserTypes is the user types a change's payload names as subjects, in the two shapes
// pendingChangeNamesUserType matches: a flat subject_type and subject, or a subjects list.
func proposalUserTypes(payload json.RawMessage) []string {
	type subject struct {
		SubjectType string `json:"subject_type"`
		Subject     string `json:"subject"`
	}
	var p struct {
		subject
		Subjects []subject `json:"subjects"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return nil
	}
	var out []string
	for _, sub := range append(p.Subjects, p.subject) {
		if sub.SubjectType == string(types.CapabilitySubjectUserType) {
			out = append(out, sub.Subject)
		}
	}
	return out
}

// pendingNameHolders matches the changes that hold a profile name: a create of it, and an update that
// renames a profile to it (its payload name differs from the stored profile's, so a same-name update
// and an update of a profile that is gone hold nothing). $1 is the target kind, $2 the name.
const pendingNameHolders = `target_kind = $1 AND state = 'pending' AND payload->>'name' = $2 AND (
	op = 'create' OR (op = 'update' AND payload->>'name' <> (SELECT p.name FROM governance_units p WHERE p.id::text = target_key)))`

// claimCreateName holds the name a create or a rename takes: a create's target key is the id it mints,
// so a second create of the same name would otherwise be a second target, and a rename of another
// profile to a pending create's name is a second claim on it; none of them could all apply. Under the
// target lock for the kind's creates of that name, a lapsed pending holder of it is moved to expired
// (returned) and a live one is *ErrGovernanceChangePending naming it. The name is the payload's "name";
// whether an update renames is read on this transaction, after the lock. A change that is neither a
// create nor a rename, or names nothing, holds nothing.
func claimCreateName(ctx context.Context, tx pgx.Tx, ch types.GovernanceChange) ([]ExpiredGovernanceChange, error) {
	var p struct {
		Name string `json:"name"`
	}
	if (ch.Op != "create" && ch.Op != "update") || json.Unmarshal(ch.Payload, &p) != nil || p.Name == "" {
		return nil, nil
	}
	if err := LockGovernanceTarget(ctx, tx, ch.TargetKind, "create", p.Name); err != nil {
		return nil, err
	}
	if ch.Op == "update" {
		renames, err := renamesUnit(ctx, tx, ch, p.Name)
		if err != nil || !renames {
			return nil, err
		}
	}
	rows, err := tx.Query(ctx, `
		UPDATE governance_changes SET state = 'expired', decided_at = now()
		WHERE `+pendingNameHolders+` AND expires_at <= now()
		RETURNING id, target_key`, ch.TargetKind, p.Name)
	if err != nil {
		return nil, fmt.Errorf("store: expire lapsed governance name holders: %w", err)
	}
	lapsed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ExpiredGovernanceChange])
	if err != nil {
		return nil, fmt.Errorf("store: expire lapsed governance name holders: %w", err)
	}
	var live uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM governance_changes WHERE `+pendingNameHolders+` LIMIT 1`,
		ch.TargetKind, p.Name).Scan(&live)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return lapsed, nil
	case err != nil:
		return nil, fmt.Errorf("store: read a pending holder of the same name: %w", err)
	}
	return nil, &ErrGovernanceChangePending{ID: live}
}

// renamesUnit reports whether an update of a profile carries a name other than the stored one.
func renamesUnit(ctx context.Context, tx pgx.Tx, ch types.GovernanceChange, name string) (bool, error) {
	if ch.TargetKind != types.GovernanceTargetUnit {
		return false, nil
	}
	var cur string
	err := tx.QueryRow(ctx, `SELECT name FROM governance_units WHERE id::text = $1`, ch.TargetKey).Scan(&cur)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("store: read the profile a change renames: %w", err)
	}
	return cur != name, nil
}

// pendingRefusal names the live change that holds ch's target; the failed transaction is gone, so it
// reads on the pool. A change that was decided in the meantime leaves a plain conflict.
func (s PG) pendingRefusal(ctx context.Context, ch types.GovernanceChange) error {
	var id uuid.UUID
	err := s.Pool.QueryRow(ctx, `SELECT id FROM governance_changes WHERE target_kind = $1 AND target_key = $2 AND state = 'pending'`,
		ch.TargetKind, ch.TargetKey).Scan(&id)
	if err != nil {
		return ErrConflict
	}
	return &ErrGovernanceChangePending{ID: id}
}

// ListGovernanceChanges returns changes newest first. state narrows to one state ("" is every state);
// a pending row past its expiry reads as expired. The pending list is every pending change, which
// governance_changes_one_pending bounds to one per target, so a caller that filters it by who may see
// a change misses none; any other state returns at most MaxGovernanceChangeList+1.
func (s PG) ListGovernanceChanges(ctx context.Context, state string) ([]types.GovernanceChange, error) {
	q := `SELECT ` + governanceChangeColsRead + ` FROM governance_changes`
	var args []any
	if state != "" {
		q = `SELECT * FROM (` + q + `) c WHERE c.state = $1`
		args = append(args, state)
	}
	q += ` ORDER BY proposed_at DESC, id`
	if state != types.GovernanceChangePending {
		q += fmt.Sprintf(` LIMIT %d`, MaxGovernanceChangeList+1)
	}
	return collect(ctx, s.Pool, "list", "governance changes", q, args, scanGovernanceChange)
}

// GetGovernanceChange returns one change, ErrNotFound when none; a pending row past its expiry reads
// as expired.
func (s PG) GetGovernanceChange(ctx context.Context, id uuid.UUID) (types.GovernanceChange, error) {
	return scanGovernanceChange(s.Pool.QueryRow(ctx,
		`SELECT `+governanceChangeColsRead+` FROM governance_changes WHERE id = $1`, id))
}

// SetGovernanceChangeNote replaces the note on a change that is still pending and unexpired, and returns
// the change. ErrNotFound when no such change; *ErrGovernanceChangeNotPending (with the state it reads
// as now) when it is decided or has lapsed.
func (s PG) SetGovernanceChangeNote(ctx context.Context, id uuid.UUID, note types.ChangeNote) (types.GovernanceChange, error) {
	out, err := scanGovernanceChange(s.Pool.QueryRow(ctx, `
		UPDATE governance_changes SET note_reason = $2, note_ticket = $3
		WHERE id = $1 AND state = 'pending' AND expires_at > now()
		RETURNING `+governanceChangeCols, id, note.Reason, note.Ticket))
	if !errors.Is(err, ErrNotFound) {
		return out, err
	}
	cur, gerr := s.GetGovernanceChange(ctx, id)
	if gerr != nil {
		return types.GovernanceChange{}, gerr
	}
	return cur, &ErrGovernanceChangeNotPending{State: cur.State}
}

// DecideGovernanceChange decides one change in one transaction:
//
//  1. lock the change row;
//  2. require it pending and unexpired. A lapsed pending row is moved to expired here and that is
//     committed, and the caller gets *ErrGovernanceChangeNotPending with Lapsed set;
//  3. run fn on the transaction (the target's checks and apply);
//  4. read the expiry again, now that fn holds the target's locks and those of any user type it wrote.
//     A change that lapsed while fn waited on them is refused as in step 2, with fn's write rolled
//     back: a user type delete that ran in that wait saw the change as expired, so the type fn found
//     may be a new one made at the same id;
//  5. move the row to d.To, stamping the decider and the time;
//  6. commit.
//
// fn returning ErrGovernanceChangeStale moves the row to stale instead and commits that. Any other
// error from fn, or from the state move, rolls the whole transaction back: a target written by fn is
// then unwritten and the change is still pending. ErrNotFound when no such change.
func (s PG) DecideGovernanceChange(ctx context.Context, id uuid.UUID, d GovernanceDecision, fn GovernanceDecideFunc) (types.GovernanceChange, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.GovernanceChange{}, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	var lapsed bool
	cur, err := scanGovernanceChangeInto(tx.QueryRow(ctx,
		`SELECT `+governanceChangeCols+`, expires_at <= now() FROM governance_changes WHERE id = $1 FOR UPDATE`, id), &lapsed)
	if err != nil {
		return types.GovernanceChange{}, err
	}
	if cur.State != types.GovernanceChangePending {
		return cur, &ErrGovernanceChangeNotPending{State: cur.State}
	}
	if lapsed {
		if _, err := tx.Exec(ctx, `UPDATE governance_changes SET state = 'expired', decided_at = now() WHERE id = $1`, id); err != nil {
			return cur, fmt.Errorf("store: expire a governance change: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return cur, err
		}
		cur.State = types.GovernanceChangeExpired
		return cur, &ErrGovernanceChangeNotPending{State: types.GovernanceChangeExpired, Lapsed: true}
	}
	if fn != nil {
		if ferr := fn(tx, cur); ferr != nil {
			if errors.Is(ferr, ErrGovernanceApprovalRecorded) {
				// The approval row is written and the change row is left as it is.
				if err := tx.Commit(ctx); err != nil {
					return cur, err
				}
				return cur, ferr
			}
			if !errors.Is(ferr, ErrGovernanceChangeStale) {
				return cur, ferr
			}
			// The target was never written (the staleness check precedes the apply), so this commit
			// carries only the state.
			if _, err := tx.Exec(ctx, `UPDATE governance_changes SET state = 'stale', decided_at = now() WHERE id = $1`, id); err != nil {
				return cur, fmt.Errorf("store: mark a governance change stale: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return cur, err
			}
			cur.State = types.GovernanceChangeStale
			return cur, ferr
		}
		var lapsedInApply bool
		if err := tx.QueryRow(ctx, `SELECT expires_at <= clock_timestamp() FROM governance_changes WHERE id = $1`, id).Scan(&lapsedInApply); err != nil {
			return cur, fmt.Errorf("store: read a governance change's expiry: %w", err)
		}
		if lapsedInApply {
			db.Rollback(ctx, tx) // unwrites fn's apply
			if _, err := s.Pool.Exec(ctx, `UPDATE governance_changes SET state = 'expired', decided_at = now() WHERE id = $1 AND state = 'pending'`, id); err != nil {
				return cur, fmt.Errorf("store: expire a governance change: %w", err)
			}
			cur.State = types.GovernanceChangeExpired
			return cur, &ErrGovernanceChangeNotPending{State: types.GovernanceChangeExpired, Lapsed: true}
		}
	}
	out, err := scanGovernanceChange(tx.QueryRow(ctx, `
		UPDATE governance_changes
		SET state = $2, decided_by = $3, decided_by_email = $4, decided_at = now(), reason = $5
		WHERE id = $1 AND state = 'pending'
		RETURNING `+governanceChangeCols, id, d.To, d.By, d.ByEmail, d.Reason))
	if err != nil {
		return cur, fmt.Errorf("store: record a governance decision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return cur, err
	}
	return out, nil
}

// DryRunGovernance runs fn on a transaction that is always rolled back, and returns fn's error. It is
// how a proposal learns whether a write would be accepted (and what it would produce) by running the
// very code that applies it, with nothing left behind.
func (s PG) DryRunGovernance(ctx context.Context, fn func(q Querier) error) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer db.Rollback(ctx, tx) // always rolled back
	return fn(tx)
}

// EraseGovernanceChangePersonalFields clears the proposer and decider (their emails too, the reason a
// decider typed, and the reason a proposer typed into a runner trust change's payload) of every change
// whose recorded principal is one of principals or whose recorded email is one of emails (case
// folded), and returns how many change rows it touched. It also deletes their approval rows (the same
// match), on every change, and clears their principal from the created_by and updated_by of every egress
// list source (not counted in the return). A principal is
// never matched against the email column: that column holds the claim the proposer signed in with,
// which can spell another person's principal. A pending change whose proposer is erased leaves
// pending in the same statement (to expired), so a change with no recorded proposer can never be
// approved. Idempotent: a row already cleared matches nothing.
func (s PG) EraseGovernanceChangePersonalFields(ctx context.Context, principals, emails []string) (int, error) {
	if len(principals)+len(emails) == 0 {
		return 0, nil
	}
	var touched int
	err := s.inTx(ctx, func(q Querier) error {
		tag, err := q.Exec(ctx, `
		UPDATE governance_changes SET
			state = CASE WHEN state = 'pending' AND (proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2))
			             THEN 'expired' ELSE state END,
			decided_at = CASE WHEN state = 'pending' AND (proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2))
			                  THEN now() ELSE decided_at END,
			proposed_by       = CASE WHEN proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2) THEN '' ELSE proposed_by END,
			proposed_by_email = CASE WHEN proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2) THEN '' ELSE proposed_by_email END,
			decided_by        = CASE WHEN decided_by = ANY($1) OR lower(decided_by_email) = ANY($2) THEN '' ELSE decided_by END,
			decided_by_email  = CASE WHEN decided_by = ANY($1) OR lower(decided_by_email) = ANY($2) THEN '' ELSE decided_by_email END,
			note_reason       = CASE WHEN proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2) THEN '' ELSE note_reason END,
			note_ticket       = CASE WHEN proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2) THEN '' ELSE note_ticket END,
			reason            = CASE WHEN decided_by = ANY($1) OR lower(decided_by_email) = ANY($2) THEN '' ELSE reason END,
			payload           = CASE WHEN target_kind = $3 AND (proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2))
			                         THEN jsonb_set(payload, '{reason}', '""'::jsonb) ELSE payload END
		WHERE proposed_by = ANY($1) OR lower(proposed_by_email) = ANY($2)
		   OR decided_by = ANY($1) OR lower(decided_by_email) = ANY($2)`,
			principals, lowerAll(emails), types.GovernanceTargetRunnerTrust)
		if err != nil {
			return err
		}
		touched = int(tag.RowsAffected())
		// An erased person's approval rows go on every change, pending or decided: blanking one would leave an
		// empty approver, which reads as the admin token. A decided change keeps its history in its audit rows.
		if _, err = q.Exec(ctx, `DELETE FROM governance_change_approvals WHERE approver = ANY($1) OR lower(approver_email) = ANY($2)`,
			principals, lowerAll(emails)); err != nil {
			return err
		}
		// An egress list source names who created and last changed it by principal only, so only a principal
		// matches. Its generation, revision and content stay: the list is the unit's policy, not the person's.
		_, err = q.Exec(ctx, `UPDATE egress_list_sources
			SET created_by = CASE WHEN created_by = ANY($1) THEN '' ELSE created_by END,
			    updated_by = CASE WHEN updated_by = ANY($1) THEN '' ELSE updated_by END
			WHERE created_by = ANY($1) OR updated_by = ANY($1)`, principals)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store: erase governance change personal fields: %w", err)
	}
	return touched, nil
}

func lowerAll(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strings.ToLower(v)
	}
	return out
}

func scanGovernanceChange(row pgx.Row) (types.GovernanceChange, error) {
	return scanGovernanceChangeInto(row, nil)
}

// scanGovernanceChangeInto is scanGovernanceChange plus one trailing boolean column some reads add.
func scanGovernanceChangeInto(row pgx.Row, extra *bool) (types.GovernanceChange, error) {
	var c types.GovernanceChange
	var noteReason, noteTicket string
	dest := []any{&c.ID, &c.TargetKind, &c.Op, &c.TargetKey, &c.Payload, &c.Diff, &c.BaseHash, &c.DeploymentHash,
		&c.ProposedBy, &c.ProposedByEmail, &c.ProposedAt, &c.ExpiresAt, &c.State,
		&c.DecidedBy, &c.DecidedByEmail, &c.DecidedAt, &c.Reason, &noteReason, &noteTicket,
		&c.RequiredApprovals, &c.RequireSecurity, &c.DraftedWithSession}
	if extra != nil {
		dest = append(dest, extra)
	}
	err := row.Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.GovernanceChange{}, ErrNotFound
	}
	if err != nil {
		return types.GovernanceChange{}, fmt.Errorf("store: scan governance change: %w", err)
	}
	if noteReason != "" || noteTicket != "" {
		c.Note = &types.ChangeNote{Reason: noteReason, Ticket: noteTicket}
	}
	return c, nil
}

// DraftingAssistantSession is the id of principal's newest compose session on target kind and key that the person
// may have saved from: live, or ended after endedAfter, and holding a proposal followed by a person edit that
// changed at least one field (an accepted part posts one). A session whose events the retention sweep deleted
// holds neither, so it never matches. ErrNotFound when there is none, and for an empty principal.
func (s PG) DraftingAssistantSession(ctx context.Context, principal, kind, key string, endedAfter time.Time) (uuid.UUID, error) {
	if principal == "" {
		return uuid.Nil, ErrNotFound
	}
	id, err := scanUUID(s.Pool.QueryRow(ctx, `
		SELECT s.id FROM assistant_sessions s
		WHERE s.principal = $1 AND s.purpose = 'compose' AND s.target_kind = $2 AND s.target_key = $3
		  AND (s.state <> 'ended' OR s.ended_at > $4)
		  AND EXISTS (
			SELECT 1 FROM assistant_session_events e
			WHERE e.session_id = s.id AND e.kind = 'person_edit'
			  AND jsonb_typeof(e.payload->'changed') = 'array' AND e.payload->'changed' <> '[]'::jsonb
			  AND e.seq > (SELECT min(p.seq) FROM assistant_session_events p WHERE p.session_id = s.id AND p.kind = 'proposal'))
		ORDER BY s.created_at DESC, s.id LIMIT 1`, principal, kind, key, endedAfter))
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("store: read the drafting assistant session: %w", err)
	}
	return id, nil
}
