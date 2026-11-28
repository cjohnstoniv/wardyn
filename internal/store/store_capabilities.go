// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Capability grants and the per-kind enforcement switch (migration 0042).
// Kept out of store.go on purpose, mirroring store_sshkeys.go's split.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const capabilityGrantCols = `id, subject_type, subject, capability, value, effect, created_at, created_by`

// UpsertCapabilityGrant writes one grant, keyed on the natural
// (subject_type, subject, capability, value) UNIQUE: re-granting the same
// triple FLIPS the effect in place rather than leaving two contradictory rows
// (which would resolve as a permanent deny). The returned row carries the
// EXISTING id on a conflict, not g.ID, so a re-submit gets the id the DELETE
// route needs.
func (s PG) UpsertCapabilityGrant(ctx context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error) {
	var out types.CapabilityGrant
	err := s.inTx(ctx, func(q Querier) error {
		// The lock an approval of a held change to this grant takes too.
		if err := LockGovernanceTarget(ctx, q, "capability_grant", string(g.SubjectType), g.Subject, g.Capability, g.Value); err != nil {
			return err
		}
		var err error
		out, err = UpsertCapabilityGrantQ(ctx, q, g)
		return err
	})
	return out, err
}

// UpsertCapabilityGrantQ is UpsertCapabilityGrant's statement on q. A held governance change applies
// through it inside the decision transaction. A user type subject must exist (*ErrUserTypeSubjectUnknown).
func UpsertCapabilityGrantQ(ctx context.Context, q Querier, g types.CapabilityGrant) (types.CapabilityGrant, error) {
	if g.SubjectType == types.CapabilitySubjectUser {
		if err := ruleDelegatePersonSubject(ctx, q, "capability_grants.subject", g.Subject); err != nil {
			return types.CapabilityGrant{}, err
		}
	}
	if g.SubjectType == types.CapabilitySubjectUserType {
		if err := lockUserTypeSubjects(ctx, q, []string{g.Subject}); err != nil {
			return types.CapabilityGrant{}, err
		}
	}
	if g.ID == uuid.Nil {
		g.ID = uuid.New()
	}
	const stmt = `
		INSERT INTO capability_grants (id, subject_type, subject, capability, value, effect, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (subject_type, subject, capability, value) DO UPDATE
			SET effect = EXCLUDED.effect, created_by = EXCLUDED.created_by
		RETURNING ` + capabilityGrantCols
	return scanCapabilityGrant(q.QueryRow(ctx, stmt,
		g.ID, g.SubjectType, g.Subject, g.Capability, g.Value, g.Effect, g.CreatedBy))
}

// DeleteCapabilityGrant removes one grant by id and returns the row it removed.
// Returns ErrNotFound when no row matched — this is an admin-only surface, so
// there is no principal to scope the delete to and no existence oracle to worry about.
func (s PG) DeleteCapabilityGrant(ctx context.Context, id uuid.UUID) (types.CapabilityGrant, error) {
	return scanCapabilityGrant(s.Pool.QueryRow(ctx, `DELETE FROM capability_grants WHERE id = $1 RETURNING `+capabilityGrantCols, id))
}

// DeleteCapabilityGrantQ is the held-change apply's delete on q: ErrNotFound when no row matched,
// a statement failure as a plain error. It does not read the removed row back.
func DeleteCapabilityGrantQ(ctx context.Context, q Querier, id uuid.UUID) error {
	tag, err := q.Exec(ctx, `DELETE FROM capability_grants WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: delete capability grant: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetCapabilityGrantQ reads one grant by id on q, ErrNotFound when none; forUpdate locks the row.
func GetCapabilityGrantQ(ctx context.Context, q Querier, id uuid.UUID, forUpdate bool) (types.CapabilityGrant, error) {
	return scanCapabilityGrant(q.QueryRow(ctx,
		`SELECT `+capabilityGrantCols+` FROM capability_grants WHERE id = $1`+lockSuffix(forUpdate), id))
}

// GetCapabilityGrantByKeyQ reads the grant at one natural key on q, ErrNotFound when none; forUpdate
// locks the row.
func GetCapabilityGrantByKeyQ(ctx context.Context, q Querier, subjectType, subject, capability, value string, forUpdate bool) (types.CapabilityGrant, error) {
	return scanCapabilityGrant(q.QueryRow(ctx,
		`SELECT `+capabilityGrantCols+` FROM capability_grants
		 WHERE subject_type = $1 AND subject = $2 AND capability = $3 AND value = $4`+lockSuffix(forUpdate),
		subjectType, subject, capability, value))
}

// ListCapabilityGrants returns every grant, oldest first — the admin
// Permissions screen's whole table in one read.
func (s PG) ListCapabilityGrants(ctx context.Context) ([]types.CapabilityGrant, error) {
	return ListCapabilityGrantsQ(ctx, s.Pool)
}

// ListCapabilityGrantsQ is ListCapabilityGrants on q.
func ListCapabilityGrantsQ(ctx context.Context, q Querier) ([]types.CapabilityGrant, error) {
	const stmt = `SELECT ` + capabilityGrantCols + ` FROM capability_grants
		ORDER BY capability, subject_type, subject, value`
	return collect(ctx, q, "list", "capability grants", stmt, nil, scanCapabilityGrant)
}

// ListGroupDenyGrants returns the GROUP-subject DENY rows of one capability
// kind — the only rows internal/api's unresolvable-group-deny check can match.
//
// It exists because that check runs on the FAIL-CLOSED path every caller with
// an unanswerable group snapshot takes (every pre-0.7 API token, every
// request): answering it with ListCapabilityGrants would let one such token
// force an unbounded full-table read per checked value — an authorization
// question whose cost scales with table size is an availability surface, not
// just a slow page. The predicate is what internal/api applied in Go
// afterwards, moved into SQL; value-overlap matching stays in Go
// (TestCapUnresolvableGroupDenyMatchesFullScan pins the two together). The
// (subject_type, subject) index already serves it.
//
// ponytail: no EXISTS fast path in front of it. It would be a second round trip
// to save a query that already returns nothing on the deployments the fast path
// would help.
func (s PG) ListGroupDenyGrants(ctx context.Context, capability string) ([]types.CapabilityGrant, error) {
	const q = `SELECT ` + capabilityGrantCols + ` FROM capability_grants
		WHERE subject_type = 'group' AND effect = 'deny' AND capability = $1
		ORDER BY value`
	return collect(ctx, s.Pool, "list", "group deny capability grants", q,
		[]any{capability}, scanCapabilityGrant)
}

// ListCapabilityGrantsFor returns every grant that could apply to one caller:
// `all` rows, `user` rows naming any of users (the caller's lowercased sub AND
// email), `group` rows naming any of groups, and `user_type` rows naming the
// caller's one type. An empty userType matches no row, since the write
// boundary refuses an empty subject.
//
// Deliberately NOT filtered by capability: the resolver needs one kind and
// GET /me/capabilities needs all four, and one round trip serving both beats
// two indexes and two queries. Per-kind/per-value matching happens in Go.
//
// ponytail: no cache. This runs per request, on the (subject_type, subject)
// index; a process-local cache is the HA blocker OPERATIONS already names for
// other state, and a stale permission cache is a security bug, not a slow page.
// Add one only behind a shared invalidation channel.
func (s PG) ListCapabilityGrantsFor(ctx context.Context, users, groups []string, userType string) ([]types.CapabilityGrant, error) {
	// A nil Go slice binds as SQL NULL, and `x = ANY(NULL)` is NULL, not false.
	// Normalize so the predicate is always a real empty array.
	if users == nil {
		users = []string{}
	}
	if groups == nil {
		groups = []string{}
	}
	const q = `SELECT ` + capabilityGrantCols + ` FROM capability_grants
		WHERE subject_type = 'all'
		   OR (subject_type = 'user'  AND subject = ANY($1::text[]))
		   OR (subject_type = 'group' AND subject = ANY($2::text[]))
		   OR (subject_type = 'user_type' AND subject = $3)
		ORDER BY capability, subject_type, subject, value`
	return collect(ctx, s.Pool, "list", "capability grants for subject", q,
		[]any{users, groups, userType}, scanCapabilityGrant)
}

// GetCapabilityEnforcement returns the per-kind switch map. An ABSENT row means
// NOT ENFORCED, so the returned map is sparse by design and a missing key reads
// as false — that default is the whole zero-config back-compat story (see the
// migration). Never nil.
func (s PG) GetCapabilityEnforcement(ctx context.Context) (map[string]bool, error) {
	return GetCapabilityEnforcementQ(ctx, s.Pool)
}

// GetCapabilityEnforcementQ is GetCapabilityEnforcement on q.
func GetCapabilityEnforcementQ(ctx context.Context, q Querier) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT capability, enabled FROM capability_enforcement`)
	if err != nil {
		return nil, fmt.Errorf("store: get capability enforcement: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		var enabled bool
		if err := rows.Scan(&k, &enabled); err != nil {
			return nil, fmt.Errorf("store: scan capability enforcement: %w", err)
		}
		out[k] = enabled
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: get capability enforcement: %w", err)
	}
	return out, nil
}

// PutCapabilityEnforcement replaces the WHOLE switch map: any capability not
// named in enabled loses its row (absent == not enforced). One statement, not
// a transaction: the DELETE and INSERT run against the same CTE snapshot over
// disjoint capability sets, so the pair is already atomic.
func (s PG) PutCapabilityEnforcement(ctx context.Context, enabled map[string]bool) (map[string]bool, error) {
	var out map[string]bool
	err := s.inTx(ctx, func(q Querier) error {
		// The lock an approval of a held replacement takes too.
		if err := LockGovernanceTarget(ctx, q, "capability_enforcement"); err != nil {
			return err
		}
		var err error
		out, err = PutCapabilityEnforcementQ(ctx, q, enabled)
		return err
	})
	return out, err
}

// PutCapabilityEnforcementQ is PutCapabilityEnforcement's statements on q. A held governance change
// applies through it inside the decision transaction.
func PutCapabilityEnforcementQ(ctx context.Context, q Querier, enabled map[string]bool) (map[string]bool, error) {
	caps := make([]string, 0, len(enabled))
	vals := make([]bool, 0, len(enabled))
	for k, v := range enabled {
		caps = append(caps, k)
		vals = append(vals, v)
	}
	const stmt = `
		WITH incoming AS (SELECT k, v FROM unnest($1::text[], $2::bool[]) AS t(k, v)),
		     pruned AS (DELETE FROM capability_enforcement
		                WHERE capability NOT IN (SELECT k FROM incoming))
		INSERT INTO capability_enforcement (capability, enabled, updated_at)
		SELECT k, v, now() FROM incoming
		ON CONFLICT (capability) DO UPDATE
			SET enabled = EXCLUDED.enabled, updated_at = EXCLUDED.updated_at`
	if _, err := q.Exec(ctx, stmt, caps, vals); err != nil {
		return nil, fmt.Errorf("store: put capability enforcement: %w", err)
	}
	return GetCapabilityEnforcementQ(ctx, q)
}

// ListCapabilityRestrictions returns every restricted value, kind -> set. The
// table holds one row per restricted admin-configured resource, so one read
// per resolution answers every value it asks about. Never nil.
func (s PG) ListCapabilityRestrictions(ctx context.Context) (map[string]map[string]bool, error) {
	return ListCapabilityRestrictionsQ(ctx, s.Pool)
}

// ListCapabilityRestrictionsQ is ListCapabilityRestrictions on q.
func ListCapabilityRestrictionsQ(ctx context.Context, q Querier) (map[string]map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT capability, value FROM capability_restrictions`)
	if err != nil {
		return nil, fmt.Errorf("store: list capability restrictions: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("store: scan capability restriction: %w", err)
		}
		if out[k] == nil {
			out[k] = map[string]bool{}
		}
		out[k][v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list capability restrictions: %w", err)
	}
	return out, nil
}

// SetCapabilityRestriction restricts one value (inserts its row, keeping the
// first writer's provenance) or lifts the restriction (deletes it).
func (s PG) SetCapabilityRestriction(ctx context.Context, capability, value string, restricted bool, by string) error {
	return s.inTx(ctx, func(q Querier) error {
		// The lock an approval of a held availability change takes too.
		if err := LockGovernanceTarget(ctx, q, "capability_availability", capability, value); err != nil {
			return err
		}
		return SetCapabilityRestrictionQ(ctx, q, capability, value, restricted, by)
	})
}

// SetCapabilityRestrictionQ is SetCapabilityRestriction's statement on q.
func SetCapabilityRestrictionQ(ctx context.Context, q Querier, capability, value string, restricted bool, by string) error {
	stmt := `DELETE FROM capability_restrictions WHERE capability = $1 AND value = $2`
	args := []any{capability, value}
	if restricted {
		stmt = `INSERT INTO capability_restrictions (capability, value, created_by) VALUES ($1, $2, $3)
			ON CONFLICT (capability, value) DO NOTHING`
		args = append(args, by)
	}
	if _, err := q.Exec(ctx, stmt, args...); err != nil {
		return fmt.Errorf("store: set capability restriction: %w", err)
	}
	return nil
}

func scanCapabilityGrant(row pgx.Row) (types.CapabilityGrant, error) {
	var g types.CapabilityGrant
	err := row.Scan(&g.ID, &g.SubjectType, &g.Subject, &g.Capability, &g.Value,
		&g.Effect, &g.CreatedAt, &g.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.CapabilityGrant{}, ErrNotFound
	}
	if err != nil {
		return types.CapabilityGrant{}, fmt.Errorf("store: scan capability grant: %w", err)
	}
	return g, nil
}
