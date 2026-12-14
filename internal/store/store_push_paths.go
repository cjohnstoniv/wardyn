// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// A held push's complete path list (migration 0085_push_content_paths).
package store

import (
	"context"
	"errors"
	"hash/crc32"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrPushPathListCap is RecordPushPathList's refusal: the run already has
// its limit of lists.
var ErrPushPathListCap = errors.New("store: this run has stored its limit of push path lists")

// PushPathListStore keeps each push_content approval's types.PushPathList.
// Like PrincipalPrefStore it is not part of Store, so the api test doubles
// need not grow it; the api type-asserts it.
type PushPathListStore interface {
	// RecordPushPathList stores approvalID's list once, for runID, with its
	// audit row ev (nil: none) in the same transaction. A second call for the
	// same approval stores nothing and reports false; a list past the run's
	// limit returns ErrPushPathListCap. Count and insert are one step, so
	// concurrent calls for a run serialize.
	RecordPushPathList(ctx context.Context, approvalID, runID uuid.UUID, l types.PushPathList, limit int, ev *types.AuditEvent) (bool, error)
	// GetPushPathList returns approvalID's list, or ErrNotFound.
	GetPushPathList(ctx context.Context, approvalID uuid.UUID) (types.PushPathList, error)
	// CountPushPathLists counts the lists stored for runID's approvals.
	CountPushPathLists(ctx context.Context, runID uuid.UUID) (int, error)
}

var _ PushPathListStore = PG{}

// PushPathListRaise is what a push_content raise sends with its list: the
// list, the run's limit of lists, and the list's audit row.
type PushPathListRaise struct {
	List  types.PushPathList
	Limit int
	Audit types.AuditEvent
}

type pushPathListKey struct{}

// WithPushPathList makes CreateApproval of a push_content row store r's list
// and audit row in the approval's own transaction, so the row is never
// PENDING without them. With the run already holding r.Limit lists it
// refuses with ErrPushPathListCap and inserts nothing. A raise that joins a
// PENDING row inserts nothing, so the limit charges new rows only.
func WithPushPathList(ctx context.Context, r PushPathListRaise) context.Context {
	return context.WithValue(ctx, pushPathListKey{}, r)
}

// pushPathListOf is the list CreateApproval stores with a, if any.
func pushPathListOf(ctx context.Context, a types.ApprovalRequest) (PushPathListRaise, bool) {
	r, ok := ctx.Value(pushPathListKey{}).(PushPathListRaise)
	return r, ok && a.Kind == types.ApprovalPushContent
}

// lockRunPushPathLists takes runID's path-list lock in tx, then reads whether
// approvalID has a list and how many runID's approvals hold. The tx must be
// READ COMMITTED: the count after the lock must see rows the previous holder
// committed, which a REPEATABLE READ snapshot would not.
func lockRunPushPathLists(ctx context.Context, tx pgx.Tx, approvalID, runID uuid.UUID) (exists bool, n int, err error) {
	// A crc32 collision only serializes two runs' raises.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`,
		db.PushPathListLockClass, int32(crc32.ChecksumIEEE(runID[:]))); err != nil {
		return false, 0, err
	}
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM push_content_paths WHERE approval_id = $1),
		       (SELECT count(*) FROM push_content_paths p JOIN approvals a ON a.id = p.approval_id WHERE a.run_id = $2)`,
		approvalID, runID).Scan(&exists, &n)
	return exists, n, err
}

// insertPushPathListTx inserts approvalID's list and its audit row ev (nil:
// none) in tx.
func insertPushPathListTx(ctx context.Context, tx pgx.Tx, approvalID uuid.UUID, l types.PushPathList, ev *types.AuditEvent) error {
	// Appended onto an empty slice: pgx sends a nil one as NULL, and paths is
	// NOT NULL.
	if _, err := tx.Exec(ctx, `INSERT INTO push_content_paths (approval_id, paths, truncated) VALUES ($1, $2, $3)`,
		approvalID, append([]string{}, l.Paths...), l.Truncated); err != nil {
		return err
	}
	if ev == nil {
		return nil
	}
	return InsertAuditEventTx(ctx, tx, ev)
}

// emitPushPathListRow sends a committed list's audit row to the sinks: it was
// written past every recorder chain.
func (s PG) emitPushPathListRow(ctx context.Context, ev *types.AuditEvent) {
	if s.SIEM != nil && ev != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), *ev)
	}
}

func (s PG) RecordPushPathList(ctx context.Context, approvalID, runID uuid.UUID, l types.PushPathList, limit int, ev *types.AuditEvent) (bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	exists, n, err := lockRunPushPathLists(ctx, tx, approvalID, runID)
	switch {
	case err != nil:
		return false, err
	case exists:
		return false, nil
	case n >= limit:
		return false, ErrPushPathListCap
	}
	if err := insertPushPathListTx(ctx, tx, approvalID, l, ev); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.emitPushPathListRow(ctx, ev)
	return true, nil
}

func (s PG) GetPushPathList(ctx context.Context, approvalID uuid.UUID) (types.PushPathList, error) {
	var l types.PushPathList
	err := s.Pool.QueryRow(ctx, `SELECT paths, truncated FROM push_content_paths WHERE approval_id = $1`,
		approvalID).Scan(&l.Paths, &l.Truncated)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.PushPathList{}, ErrNotFound
	}
	return l, err
}

func (s PG) CountPushPathLists(ctx context.Context, runID uuid.UUID) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FROM push_content_paths p JOIN approvals a ON a.id = p.approval_id
		WHERE a.run_id = $1`, runID).Scan(&n)
	return n, err
}
