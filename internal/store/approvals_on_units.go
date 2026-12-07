// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ApprovalsOnUnitsPager is the read behind GET /approvals?decidable_by=me for a caller who decides holds
// they did not raise: the PENDING approvals on runs launched in a set of units. A capability interface like
// ApprovalsForRunsPager. An absent implementation fails CLOSED at the api call site (the list refuses
// rather than leaving a decider's holds out).
type ApprovalsOnUnitsPager interface {
	// ListPendingApprovalsOnUnits returns every PENDING approval whose run was launched in one of units, newest
	// request first. The set is small: a pending request stops waiting when its budget or its run ends.
	ListPendingApprovalsOnUnits(ctx context.Context, units []uuid.UUID) ([]types.ApprovalRequest, error)
}

var _ ApprovalsOnUnitsPager = PG{}

// ListPendingApprovalsOnUnits — see ApprovalsOnUnitsPager. The partial pending index bounds the read to the
// pending set; the unit test is a semi-join over agent_runs.
func (s PG) ListPendingApprovalsOnUnits(ctx context.Context, units []uuid.UUID) ([]types.ApprovalRequest, error) {
	if len(units) == 0 {
		return []types.ApprovalRequest{}, nil
	}
	q := `
		SELECT ` + approvalCols + `
		FROM approvals
		WHERE state = 'PENDING' AND run_id IN (SELECT id FROM agent_runs WHERE unit_id = ANY($1))
		ORDER BY requested_at DESC`
	return collect(ctx, s.Pool, "list", "pending approvals on units", q, []any{units}, scanApproval)
}

// DecidableCursor is the position after which the next page of ListPendingDecidableCandidates reads: the last
// row of the page before it, in the order the page is read (requested_at newest first, then id ascending).
type DecidableCursor struct {
	RequestedAt time.Time
	ID          uuid.UUID
}

// DecidableCandidateQuery is one page of the candidates GET /approvals?decidable_by=me checks against the live
// authority. Scoped false reads the PENDING approvals of every run (a security operator's); Scoped true reads
// those on runs Creator created or launched in one of Units. RunID, when set, narrows either to one run. After,
// when set, skips what a page already read. Limit bounds the page, 1 or more.
type DecidableCandidateQuery struct {
	Scoped  bool
	Creator string
	Units   []uuid.UUID
	RunID   uuid.UUID
	After   *DecidableCursor
	Limit   int
}

// DecidableCandidate is one row of a page and whether it is on a run the query's Creator created: such a row
// is the caller's own, which a row reached only through a unit is not. False for every row of an unscoped query.
type DecidableCandidate struct {
	types.ApprovalRequest
	Mine bool
}

// mineRow reads the one column after approvalCols into mine, so scanApproval stays the only reader of its list.
type mineRow struct {
	pgx.Row
	mine *bool
}

func (m mineRow) Scan(dest ...any) error { return m.Row.Scan(append(dest, m.mine)...) }

// ApprovalsDecidablePager is the read behind GET /approvals?decidable_by=me that pages in the database: the run
// and scope predicates and the page bound are in the query, so a busy organisation's unrelated backlog is never
// read. A capability interface like ApprovalsOnUnitsPager; the api falls back to that and
// ApprovalsByRunCreatorPager where it is absent, and still fails closed where those are.
type ApprovalsDecidablePager interface {
	// ListPendingDecidableCandidates returns at most q.Limit PENDING approvals matching q, newest request first
	// and by id ascending within one instant (the order the unpaged read is cut in), so a page boundary is stable.
	ListPendingDecidableCandidates(ctx context.Context, q DecidableCandidateQuery) ([]DecidableCandidate, error)
}

var _ ApprovalsDecidablePager = PG{}

// ListPendingDecidableCandidates — see ApprovalsDecidablePager. The partial pending index bounds every page to the
// pending set, which is small (a pending request stops waiting when its budget or its run ends); the run, scope
// and keyset tests are row filters over it and the order is a sort of it, so no index of its own is needed.
func (s PG) ListPendingDecidableCandidates(ctx context.Context, q DecidableCandidateQuery) ([]DecidableCandidate, error) {
	where, args, mine := `state = 'PENDING'`, []any{}, `false`
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if q.RunID != uuid.Nil {
		where += ` AND run_id = ` + arg(q.RunID)
	}
	if q.Scoped {
		units := q.Units
		if units == nil {
			units = []uuid.UUID{}
		}
		creator := arg(q.Creator)
		mine = `run_id IN (SELECT id FROM agent_runs WHERE created_by = ` + creator + `)`
		where += ` AND run_id IN (SELECT id FROM agent_runs WHERE created_by = ` + creator + ` OR unit_id = ANY(` + arg(units) + `))`
	}
	if q.After != nil {
		at := arg(q.After.RequestedAt)
		where += ` AND (requested_at < ` + at + ` OR (requested_at = ` + at + ` AND id > ` + arg(q.After.ID) + `))`
	}
	sql := `
		SELECT ` + approvalCols + `, ` + mine + `
		FROM approvals
		WHERE ` + where + `
		ORDER BY requested_at DESC, id ASC
		LIMIT ` + arg(q.Limit)
	return collect(ctx, s.Pool, "list", "pending decidable approval candidates", sql, args, func(row pgx.Row) (DecidableCandidate, error) {
		var c DecidableCandidate
		var err error
		c.ApprovalRequest, err = scanApproval(mineRow{row, &c.Mine})
		return c, err
	})
}
