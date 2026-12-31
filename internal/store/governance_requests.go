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

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GovernanceRequestReader lists the held requests a caller may see: pending ones, and ones decided in the last day. Optional like Pager.
type GovernanceRequestReader interface {
	ListGovernanceRequests(ctx context.Context, kinds []string, decidedSince time.Time, caller GovernanceRequestCaller, page Page) ([]types.GovernanceChange, error)
}

// GovernanceRequestCaller is who a request list is for: the principal, and the email when a request proposed under it
// is theirs too ("" otherwise). It orders the read and hides nothing.
type GovernanceRequestCaller struct{ Principal, Email string }

// ElevationSweeper deletes memberships past their end, under the graph lock, and returns them.
type ElevationSweeper interface {
	SweepExpiredMemberships(ctx context.Context, now time.Time, limit int) ([]types.GovernanceMembership, error)
}

// GovernanceRecentRequestsMax bounds the decided and lapsed requests one inbox read goes through. A read that got
// this many may have left older ones out.
const GovernanceRecentRequestsMax = 10000

// ListGovernanceRequests is the changes of the request kinds that are pending, or were decided or lapsed
// undecided at or after decidedSince, newest first. Every pending one still inside its TTL is returned, so a
// caller that filters them by who may see a request misses none; of the decided ones and the lapsed ones
// (read as expired, dated by their expiry) at most GovernanceRecentRequestsMax: caller's own first, then the
// most recent by decision or expiry. Both halves test expiry as the
// read state does (expires_at <= now(), one database clock reading per statement), so a row is in exactly one.
// page cuts that candidate set, in the order proposed_at then id, both newest first: the id is the unique
// tiebreak. The zero Page reads every candidate.
func (s PG) ListGovernanceRequests(ctx context.Context, kinds []string, decidedSince time.Time, caller GovernanceRequestCaller, page Page) ([]types.GovernanceChange, error) {
	const q = `(SELECT ` + governanceChangeColsRead + ` FROM governance_changes
			WHERE target_kind = ANY($1) AND state = 'pending' AND expires_at > now())
		UNION ALL
		(SELECT ` + governanceChangeColsRead + ` FROM governance_changes
			WHERE target_kind = ANY($1)
				AND ((state NOT IN ('pending', 'expired') AND decided_at >= $2)
					OR (state IN ('pending', 'expired') AND expires_at <= now() AND expires_at >= $2))
			ORDER BY (proposed_by = $4 OR ($5 <> '' AND lower(proposed_by_email) = lower($5))) DESC,
				COALESCE(decided_at, expires_at) DESC, id DESC LIMIT $3)
		ORDER BY proposed_at DESC, id DESC`
	stmt, args := page.appendTo(q, []any{kinds, decidedSince, GovernanceRecentRequestsMax, caller.Principal, caller.Email})
	return collect(ctx, s.Pool, "list", "governance requests", stmt, args, scanGovernanceChange)
}

// SweepExpiredMemberships deletes at most limit memberships whose end is at or before now, in one
// transaction under the graph lock, and returns them. A row another transaction holds is left for the
// next pass.
func (s PG) SweepExpiredMemberships(ctx context.Context, now time.Time, limit int) ([]types.GovernanceMembership, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if err := LockGovernanceGraph(ctx, tx); err != nil {
		return nil, err
	}
	out, err := collect(ctx, tx, "sweep", "expired governance memberships", `
		DELETE FROM governance_memberships WHERE id IN (
			SELECT id FROM governance_memberships WHERE expires_at <= $1 ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)
		RETURNING `+governanceMembershipCols, []any{now, limit}, scanGovernanceMembership)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// ExpiredMembership is a membership past its end with the governance change that wrote it (nil when none was
// recorded: a row written before the change id was kept, or by no elevation).
type ExpiredMembership struct {
	types.GovernanceMembership
	ChangeID *uuid.UUID
}

func scanExpiredMembership(row pgx.Row) (ExpiredMembership, error) {
	var e ExpiredMembership
	a := &e.GovernanceMembership
	err := row.Scan(&a.ID, &a.SubjectType, &a.Subject, &a.UnitID, &a.Priority, &a.CreatedAt, &a.CreatedBy, &a.Home,
		&a.Legacy, &a.ExpiresAt, &e.ChangeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExpiredMembership{}, ErrNotFound
	}
	if err != nil {
		return ExpiredMembership{}, fmt.Errorf("store: scan expired governance membership: %w", err)
	}
	return e, nil
}

// GetMembershipWithChangeQ is the membership at one natural key, live or ended, with the change that wrote it
// (nil when none was recorded); ErrNotFound when there is none.
func GetMembershipWithChangeQ(ctx context.Context, q Querier, unitID uuid.UUID, subjectType, subject string) (ExpiredMembership, error) {
	return scanExpiredMembership(q.QueryRow(ctx, `SELECT `+governanceMembershipCols+`, change_id FROM governance_memberships
		WHERE unit_id = $1 AND subject_type = $2 AND subject = $3`, unitID, subjectType, subject))
}

// SetMembershipChangeQ records the governance change that wrote membership id, on the transaction that wrote it.
func SetMembershipChangeQ(ctx context.Context, q Querier, id, changeID uuid.UUID) error {
	tag, err := q.Exec(ctx, `UPDATE governance_memberships SET change_id = $2 WHERE id = $1`, id, changeID)
	if err != nil {
		return fmt.Errorf("store: record a governance membership's change: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteExpiredMembershipAtKeyQ deletes the membership at one natural key on q when its end has passed,
// and returns it; nil when none was deleted. An approval clears an unswept row before it writes the new one.
func DeleteExpiredMembershipAtKeyQ(ctx context.Context, q Querier, unitID uuid.UUID, subjectType, subject string) (*ExpiredMembership, error) {
	m, err := scanExpiredMembership(q.QueryRow(ctx, `DELETE FROM governance_memberships
		WHERE unit_id = $1 AND subject_type = $2 AND subject = $3 AND expires_at <= now()
		RETURNING `+governanceMembershipCols+`, change_id`, unitID, subjectType, subject))
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: delete an expired governance membership: %w", err)
	}
	return &m, nil
}

// AuditedElevationSweeper sweeps ended memberships and writes each one's expiry event in the transaction that
// deletes it, so a stop between the two leaves neither or both.
type AuditedElevationSweeper interface {
	// ListExpiredMemberships is up to limit memberships whose end is at or before now, oldest first.
	ListExpiredMemberships(ctx context.Context, now time.Time, limit int) ([]ExpiredMembership, error)
	// SweepExpiredMembershipsAudited deletes the memberships named in events whose end is at or before now and that
	// no other transaction holds, appends each one's prepared event on the same transaction, and returns the events
	// appended (with the hashes their insert filled). A row not deleted here (renewed, cleared, held elsewhere)
	// appends nothing.
	SweepExpiredMembershipsAudited(ctx context.Context, now time.Time, events map[uuid.UUID]types.AuditEvent) ([]types.AuditEvent, error)
}

var _ AuditedElevationSweeper = PG{}

func (s PG) ListExpiredMemberships(ctx context.Context, now time.Time, limit int) ([]ExpiredMembership, error) {
	return collect(ctx, s.Pool, "list", "expired governance memberships", `
		SELECT `+governanceMembershipCols+`, change_id FROM governance_memberships WHERE expires_at <= $1
		ORDER BY expires_at LIMIT $2`, []any{now, limit}, scanExpiredMembership)
}

func (s PG) SweepExpiredMembershipsAudited(ctx context.Context, now time.Time, events map[uuid.UUID]types.AuditEvent) ([]types.AuditEvent, error) {
	ids := make([]uuid.UUID, 0, len(events))
	for id := range events {
		ids = append(ids, id)
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if err := LockGovernanceGraph(ctx, tx); err != nil {
		return nil, err
	}
	deleted, err := collect(ctx, tx, "sweep", "expired governance memberships", `
		DELETE FROM governance_memberships WHERE id IN (
			SELECT id FROM governance_memberships WHERE id = ANY($1::uuid[]) AND expires_at <= $2 ORDER BY expires_at FOR UPDATE SKIP LOCKED)
		RETURNING id`, []any{ids, now}, func(row pgx.Row) (uuid.UUID, error) {
		var id uuid.UUID
		return id, row.Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	out := make([]types.AuditEvent, 0, len(deleted))
	for _, id := range deleted {
		ev := events[id]
		if err := InsertAuditEventTx(ctx, tx, &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, tx.Commit(ctx)
}

// LastAppliedGovernanceChangeQ is the newest applied change at one target on q, by its decision; nil when
// none. Governance changes are never deleted, so it sees every past one.
func LastAppliedGovernanceChangeQ(ctx context.Context, q Querier, targetKind, targetKey string) (*types.GovernanceChange, error) {
	ch, err := scanGovernanceChange(q.QueryRow(ctx, `SELECT `+governanceChangeCols+` FROM governance_changes
		WHERE target_kind = $1 AND target_key = $2 AND state = 'applied'
		ORDER BY decided_at DESC LIMIT 1`, targetKind, targetKey))
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: read the last applied governance change: %w", err)
	}
	return &ch, nil
}
