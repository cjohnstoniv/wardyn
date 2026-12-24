// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// User types (migration 0071_user_types). Round-trips rows; every write is
// validated at the API boundary (internal/api/user_types.go).
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const userTypeCols = `id, name, description, priority, built_in, created_at, updated_at, created_by, incarnation`

// userTypeRowRefs counts the rows naming user type $1 (capability grants,
// governance assignments, drive grants, launch presets offered to it, service
// identities not retired, pool use policies listing it, and pending changes
// that would write it as a subject); shared
// by UserTypeReferences and DeleteUserType so the 409 count and the delete
// predicate cannot disagree.
const userTypeRowRefs = `(
	(SELECT count(*) FROM capability_grants      WHERE subject_type = 'user_type' AND subject = $1) +
	(SELECT count(*) FROM governance_memberships WHERE subject_type = 'user_type' AND subject = $1) +
	(SELECT count(*) FROM user_drive_grants      WHERE subject_type = 'user_type' AND subject = $1) +
	(SELECT count(*) FROM launch_presets         WHERE $1 = ANY(user_types)) +
	(SELECT count(*) FROM service_identities     WHERE user_type = $1 AND retired_at IS NULL) +
	(SELECT count(*) FROM runner_pool_use_policies WHERE ` + poolSubjectsNameUserType + `) +
	(SELECT count(*) FROM governance_changes     WHERE ` + pendingChangeNamesUserType + `))`

// userTypeRowRefsExist is userTypeRowRefs' boolean twin: CreateUserType uses
// it to refuse recreating an id that an orphaned subject row still names.
const userTypeRowRefsExist = `(
	EXISTS (SELECT 1 FROM capability_grants      WHERE subject_type = 'user_type' AND subject = $1) OR
	EXISTS (SELECT 1 FROM governance_memberships WHERE subject_type = 'user_type' AND subject = $1) OR
	EXISTS (SELECT 1 FROM user_drive_grants      WHERE subject_type = 'user_type' AND subject = $1) OR
	EXISTS (SELECT 1 FROM launch_presets         WHERE $1 = ANY(user_types)) OR
	EXISTS (SELECT 1 FROM service_identities     WHERE user_type = $1 AND retired_at IS NULL) OR
	EXISTS (SELECT 1 FROM runner_pool_use_policies WHERE ` + poolSubjectsNameUserType + `) OR
	EXISTS (SELECT 1 FROM governance_changes     WHERE ` + pendingChangeNamesUserType + `))`

// poolSubjectsNameUserType matches a use policy whose subjects list user type $1.
const poolSubjectsNameUserType = `subjects @> jsonb_build_array(jsonb_build_object('subject_type', 'user_type', 'subject', $1::text))`

// pendingChangeNamesUserType matches a live pending change (neither decided nor past its expiry) whose
// payload names user type $1 as a subject, in either shape proposalUserTypes reads: a flat
// subject_type and subject (a held grant or membership), or a subjects list (a held pool use policy).
// Approving it would write a row naming the type, so it holds the type as that row would. A delete
// only removes a row, so it holds nothing, as ProposeGovernanceChange takes no type lock for one.
const pendingChangeNamesUserType = `state = 'pending' AND expires_at > now() AND op <> 'delete' AND (
		(payload->>'subject_type' = 'user_type' AND payload->>'subject' = $1::text) OR
		payload->'subjects' @> jsonb_build_array(jsonb_build_object('subject_type', 'user_type', 'subject', $1::text)))`

// userTypeWriteLock serialises the writes that name or remove user type $1 without a foreign key:
// CreateServiceIdentity takes it before reading the type, DeleteUserType before its DELETE, so each
// statement after it sees the other's committed row.
const userTypeWriteLock = `SELECT pg_advisory_xact_lock(hashtextextended('user_types:' || $1, 0))`

// ErrUserTypeSubjectUnknown is a subject write's refusal when a user type it names has no row: the row
// would bind nobody today and whoever a later type of that id is given to. ID is the type.
type ErrUserTypeSubjectUnknown struct{ ID string }

func (e *ErrUserTypeSubjectUnknown) Error() string {
	return "store: user type " + e.ID + " does not exist"
}

// lockUserTypeSubjects takes userTypeWriteLock for each user type a write names, in id order and once
// each so two writers naming the same types cannot deadlock, and requires each to have a row. The
// lock is DeleteUserType's, so a type checked here stays until this transaction ends and the delete
// then sees the row it commits. The built-in type is skipped: it is never deleted. q must be a
// transaction.
func lockUserTypeSubjects(ctx context.Context, q Querier, ids []string) error {
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		if id == types.UserTypeStandard {
			continue
		}
		if _, err := q.Exec(ctx, userTypeWriteLock, id); err != nil {
			return fmt.Errorf("store: lock user type: %w", err)
		}
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_types WHERE id = $1)`, id).Scan(&exists); err != nil {
			return fmt.Errorf("store: read user type: %w", err)
		}
		if !exists {
			return &ErrUserTypeSubjectUnknown{ID: id}
		}
	}
	return nil
}

// userTypeTokenStamps counts the live (unrevoked, unexpired) API tokens and the live delegated tokens
// (the delegated lane's own predicate, $2 being now on the app clock) stamped with user type $1.
// Snapshot columns with no foreign key, so this count is what holds the type.
const userTypeTokenStamps = `(
	(SELECT count(*) FROM api_tokens WHERE user_type = $1 AND ` + apiTokenLive + `) +
	(SELECT count(*) FROM delegated_tokens t JOIN delegates d ON d.id = t.delegate_id
	 WHERE t.user_type = $1 AND ` + delegatedTokenLive + `))`

// ListUserTypes returns every type: the built-in first, then by priority
// (highest first) and name.
func (s PG) ListUserTypes(ctx context.Context) ([]types.UserType, error) {
	return ListUserTypesQ(ctx, s.Pool)
}

// ListUserTypesQ is ListUserTypes on q.
func ListUserTypesQ(ctx context.Context, q Querier) ([]types.UserType, error) {
	const stmt = `SELECT ` + userTypeCols + ` FROM user_types ORDER BY built_in DESC, priority DESC, name`
	return collect(ctx, q, "list", "user types", stmt, nil, scanUserType)
}

// GetUserType returns one type by id, or ErrNotFound.
func (s PG) GetUserType(ctx context.Context, id string) (types.UserType, error) {
	return GetUserTypeQ(ctx, s.Pool, id, false)
}

// GetUserTypeQ is GetUserType on q; forUpdate locks the row for the transaction.
func GetUserTypeQ(ctx context.Context, q Querier, id string, forUpdate bool) (types.UserType, error) {
	return scanUserType(q.QueryRow(ctx, `SELECT `+userTypeCols+` FROM user_types WHERE id = $1`+lockSuffix(forUpdate), id))
}

// ErrUserTypeIDReferenced is CreateUserType's refusal when a grant, assignment, drive grant,
// launch preset, live service identity, pool use policy, pending change or live API or delegated token still
// names the id (an orphan of a deleted type, or
// the live type's own references). It wraps ErrConflict, so a caller that only tests for a conflict is unchanged.
var ErrUserTypeIDReferenced = fmt.Errorf("%w: a grant, assignment, pool use policy, pending change, service identity or live token still names this user type id", ErrConflict)

// CreateUserType inserts a custom type (built_in is never set here).
// ErrConflict when the id or name is taken; ErrUserTypeIDReferenced (an ErrConflict) when the id is still
// named by a subject row.
func (s PG) CreateUserType(ctx context.Context, t types.UserType) (types.UserType, error) {
	const q = `
		INSERT INTO user_types (id, name, description, priority, created_by)
		SELECT $1, $3, $4, $5, $6
		WHERE NOT ` + userTypeRowRefsExist + `
		  AND NOT EXISTS (SELECT 1 FROM delegated_tokens t JOIN delegates d ON d.id = t.delegate_id
		                  WHERE t.user_type = $1 AND ` + delegatedTokenLive + `)
		  AND NOT EXISTS (SELECT 1 FROM api_tokens WHERE user_type = $1 AND ` + apiTokenLive + `)
		RETURNING ` + userTypeCols
	var out types.UserType
	err := s.Pool.QueryRow(ctx, q, t.ID, s.now(), t.Name, t.Description, t.Priority, t.CreatedBy).Scan(
		&out.ID, &out.Name, &out.Description, &out.Priority, &out.BuiltIn, &out.CreatedAt, &out.UpdatedAt, &out.CreatedBy, &out.Incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.UserType{}, ErrUserTypeIDReferenced
	}
	return out, uniqueConflict(err)
}

// UpdateUserType rewrites a type's name, description and priority; id and
// built_in never change. ErrNotFound when missing, ErrConflict on name clash.
func (s PG) UpdateUserType(ctx context.Context, t types.UserType) (types.UserType, error) {
	return UpdateUserTypeQ(ctx, s.Pool, t)
}

// UpdateUserTypeQ is UpdateUserType's statement on q. A held governance change applies through it
// inside the decision transaction.
func UpdateUserTypeQ(ctx context.Context, q Querier, t types.UserType) (types.UserType, error) {
	const stmt = `
		UPDATE user_types
		SET name = $2, description = $3, priority = $4, updated_at = now()
		WHERE id = $1
		RETURNING ` + userTypeCols
	out, err := scanUserType(q.QueryRow(ctx, stmt, t.ID, t.Name, t.Description, t.Priority))
	return out, uniqueConflict(err)
}

// UpdateUserTypeMetadata rewrites a type's name and description and never its priority, so an edit
// that was judged metadata-only cannot overwrite a priority change approved after it was read.
// ErrNotFound when missing, ErrConflict on name clash.
func (s PG) UpdateUserTypeMetadata(ctx context.Context, t types.UserType) (types.UserType, error) {
	const stmt = `
		UPDATE user_types
		SET name = $2, description = $3, updated_at = now()
		WHERE id = $1
		RETURNING ` + userTypeCols
	out, err := scanUserType(s.Pool.QueryRow(ctx, stmt, t.ID, t.Name, t.Description))
	return out, uniqueConflict(err)
}

// UserTypeReferences counts the rows userTypeRowRefs names: subject rows,
// pool use policies and pending changes that name the type.
func (s PG) UserTypeReferences(ctx context.Context, id string) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT `+userTypeRowRefs, id).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count user type references: %w", err)
	}
	return n, nil
}

// UserTypeTokenStamps counts the live API and delegated tokens stamped with the type.
func (s PG) UserTypeTokenStamps(ctx context.Context, id string) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT `+userTypeTokenStamps, id, s.now()).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count user type token stamps: %w", err)
	}
	return n, nil
}

// DeleteUserType removes a custom type that nothing names. ErrNotFound when
// no row has the id; ErrConflict when it is built in, still referenced, or
// held by a foreign key (role_mappings.user_type is ON DELETE RESTRICT). The
// reference check rides the DELETE itself, so a row written between the
// caller's check and this statement still refuses; a service identity created
// concurrently is ordered by userTypeWriteLock.
func (s PG) DeleteUserType(ctx context.Context, id string) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: delete user type: %w", err)
	}
	defer db.Rollback(ctx, tx)
	if _, err := tx.Exec(ctx, userTypeWriteLock, id); err != nil {
		return fmt.Errorf("store: delete user type: %w", err)
	}
	tag, err := tx.Exec(ctx,
		`DELETE FROM user_types WHERE id = $1 AND NOT built_in AND `+userTypeRowRefs+` = 0 AND `+userTypeTokenStamps+` = 0`, id, s.now())
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return ErrConflict
		}
		return fmt.Errorf("store: delete user type: %w", err)
	}
	if tag.RowsAffected() == 1 {
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("store: delete user type: %w", err)
		}
		return nil
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_types WHERE id = $1)`, id).Scan(&exists); err != nil {
		return fmt.Errorf("store: delete user type: %w", err)
	}
	if exists {
		return ErrConflict
	}
	return ErrNotFound
}

func uniqueConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	return err
}

func scanUserType(row pgx.Row) (types.UserType, error) {
	var t types.UserType
	err := row.Scan(&t.ID, &t.Name, &t.Description, &t.Priority, &t.BuiltIn, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy, &t.Incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.UserType{}, ErrNotFound
	}
	if err != nil {
		return types.UserType{}, fmt.Errorf("store: scan user type: %w", err)
	}
	return t, nil
}
