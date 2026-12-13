// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The group removal ledger (migration 0127's group_remove kind): one set of rows per person and group, the
// target of every step being the group's id.
const (
	JobKindGroupRemove = "group_remove"

	GroupStepSessions = "sessions"
	GroupStepTokens   = "tokens"
	GroupStepAudit    = "audit"
)

// GroupRemovalSteps are the steps StartGroupRemoval opens, in the order they run.
var GroupRemovalSteps = []string{GroupStepSessions, GroupStepTokens, GroupStepAudit}

// SearchDisplayName is the Groups filter attribute that SearchExternalID shares the rest of with Users.
const SearchDisplayName = "displayName"

// ErrScimGroupExists is a create whose externalId already names a group.
var ErrScimGroupExists = errors.New("store: scim group exists")

// ErrGroupRemovalOwed is a group delete refused because a membership it would remove has not been cut yet: a member
// is still recorded, or a removal's sessions or tokens step is still pending. The group stays.
var ErrGroupRemovalOwed = errors.New("store: a scim group member's removal is still owed")

// ScimGroup is a group the identity provider reported. ExternalID is the provider's id for it.
type ScimGroup struct {
	ID          uuid.UUID
	ExternalID  string
	DisplayName string
	CreatedAt   time.Time
}

// ScimGroupStore is optional, like LeaverStore: callers type-assert it.
type ScimGroupStore interface {
	CreateScimGroup(ctx context.Context, externalID, displayName string, now time.Time) (ScimGroup, error)
	// CreateScimGroupWithMembers stores a group and records identities as its members in one transaction: a
	// failure leaves no group, so the create can be retried. An externalId a group holds is ErrScimGroupExists.
	// It returns the members it recorded, in ScimGroupMembers' order.
	CreateScimGroupWithMembers(ctx context.Context, externalID, displayName string, identities []uuid.UUID, now time.Time) (ScimGroup, []uuid.UUID, error)
	GetScimGroup(ctx context.Context, id uuid.UUID) (ScimGroup, error)
	SearchScimGroups(ctx context.Context, attr, value string, limit int) ([]ScimGroup, error)
	RenameScimGroup(ctx context.Context, id uuid.UUID, displayName string) error
	ScimGroupMembers(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error)
	// AddScimGroupMembers records identities as members, skipping any id that names no identity.
	AddScimGroupMembers(ctx context.Context, id uuid.UUID, identities []uuid.UUID, now time.Time) error
	StartGroupRemoval(ctx context.Context, groupID, identityID uuid.UUID) error
	ResumeGroupRemoval(ctx context.Context, groupID, identityID uuid.UUID) (bool, error)
	GroupRemovalIdentities(ctx context.Context, groupID uuid.UUID) ([]uuid.UUID, error)
	// DeleteScimGroup deletes the group only when nothing it removes is still owed (ErrGroupRemovalOwed).
	DeleteScimGroup(ctx context.Context, id uuid.UUID) error
	PendingGroupRemovals(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]PendingGroupRemoval, error)
	GroupRemovalFailures(ctx context.Context, issuer, tenant string, limit int) ([]DeprovisionFailure, error)
}

// PendingGroupRemoval is one person's removal from one group with ledger rows still pending.
type PendingGroupRemoval struct {
	GroupID    uuid.UUID
	IdentityID uuid.UUID
}

var _ ScimGroupStore = PG{}

const scimGroupCols = `id, external_id, display_name, created_at`

// scimAddMembersSQL takes the group id, the identity ids and the time.
const scimAddMembersSQL = `
		INSERT INTO scim_group_members (group_id, identity_id, added_at)
		SELECT $1, i.id, $3 FROM principal_identities i WHERE i.id = ANY($2::uuid[])
		ON CONFLICT DO NOTHING`

func scanScimGroup(r pgx.Row) (ScimGroup, error) {
	var g ScimGroup
	err := r.Scan(&g.ID, &g.ExternalID, &g.DisplayName, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScimGroup{}, ErrNotFound
	}
	return g, err
}

// CreateScimGroup stores a group. An externalId any group already holds, in any case, is
// ErrScimGroupExists.
func (s PG) CreateScimGroup(ctx context.Context, externalID, displayName string, now time.Time) (ScimGroup, error) {
	g, _, err := s.CreateScimGroupWithMembers(ctx, externalID, displayName, nil, now)
	return g, err
}

// CreateScimGroupWithMembers stores a group and its initial members in one transaction; an id that names
// no identity row is skipped, as AddScimGroupMembers skips it. The member ids come from the insert itself,
// ordered by id, which is ScimGroupMembers' order for a group whose members were all added at now: the
// caller answers with them and never reads the members again after the commit.
func (s PG) CreateScimGroupWithMembers(ctx context.Context, externalID, displayName string, identities []uuid.UUID, now time.Time) (ScimGroup, []uuid.UUID, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ScimGroup{}, nil, fmt.Errorf("store: create scim group: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	g, err := scanScimGroup(tx.QueryRow(ctx, `
		INSERT INTO scim_groups (external_id, display_name, created_at) VALUES ($1, $2, $3)
		RETURNING `+scimGroupCols, strings.TrimSpace(externalID), displayName, now))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ScimGroup{}, nil, ErrScimGroupExists
	}
	if err != nil {
		return ScimGroup{}, nil, fmt.Errorf("store: create scim group: %w", err)
	}
	var members []uuid.UUID
	if len(identities) > 0 {
		members, err = collect(ctx, tx, "add", "scim group members",
			`WITH added AS (`+scimAddMembersSQL+` RETURNING identity_id) SELECT identity_id FROM added ORDER BY identity_id`,
			[]any{g.ID, identities, now}, func(r pgx.Row) (uuid.UUID, error) {
				var v uuid.UUID
				return v, r.Scan(&v)
			})
		if err != nil {
			return ScimGroup{}, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ScimGroup{}, nil, fmt.Errorf("store: create scim group: %w", err)
	}
	return g, members, nil
}

// GetScimGroup is the group stored under id, or ErrNotFound.
func (s PG) GetScimGroup(ctx context.Context, id uuid.UUID) (ScimGroup, error) {
	return scanScimGroup(s.Pool.QueryRow(ctx, `SELECT `+scimGroupCols+` FROM scim_groups WHERE id = $1`, id))
}

// SearchScimGroups is the groups a SCIM filter `attr eq value` selects, at most limit. Both attributes
// match case-insensitively. An externalId ignores outer spaces, as its unique key does; a displayName is
// compared whole, spaces included, since a create stores the name as sent.
func (s PG) SearchScimGroups(ctx context.Context, attr, value string, limit int) ([]ScimGroup, error) {
	var where, arg string
	switch attr {
	case SearchExternalID:
		where, arg = `lower(btrim(external_id)) = $1`, strings.ToLower(strings.TrimSpace(value))
	case SearchDisplayName:
		where, arg = `lower(display_name) = lower($1)`, value
	default:
		return nil, fmt.Errorf("store: search scim groups: unknown attribute %q", attr)
	}
	return collect(ctx, s.Pool, "search", "scim groups", `SELECT `+scimGroupCols+` FROM scim_groups
		WHERE `+where+` ORDER BY created_at, id LIMIT $2`,
		[]any{arg, limit}, scanScimGroup)
}

// RenameScimGroup changes a group's display name; its externalId never changes.
func (s PG) RenameScimGroup(ctx context.Context, id uuid.UUID, displayName string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE scim_groups SET display_name = $2 WHERE id = $1`, id, displayName)
	if err != nil {
		return fmt.Errorf("store: rename scim group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ScimGroupMembers is the identity ids recorded as members of the group, oldest first.
func (s PG) ScimGroupMembers(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "list", "scim group members", `SELECT identity_id FROM scim_group_members
		WHERE group_id = $1 ORDER BY added_at, identity_id`, []any{id}, func(r pgx.Row) (uuid.UUID, error) {
		var v uuid.UUID
		return v, r.Scan(&v)
	})
}

// AddScimGroupMembers records each identity as a member, leaving one already recorded as it is and
// skipping an id that names no identity row. A group that is gone is ErrNotFound. The group row is held
// FOR KEY SHARE first, the lock DeleteScimGroup's FOR UPDATE waits on: an add that a deletion finds in
// flight commits before the deletion reads the members, and an add that starts while a deletion holds the
// row waits for it and then finds no group.
func (s PG) AddScimGroupMembers(ctx context.Context, id uuid.UUID, identities []uuid.UUID, now time.Time) error {
	return s.inTx(ctx, func(q Querier) error {
		var one int
		err := q.QueryRow(ctx, `SELECT 1 FROM scim_groups WHERE id = $1 FOR KEY SHARE`, id).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock scim group for an add: %w", err)
		}
		if _, err := q.Exec(ctx, scimAddMembersSQL, id, identities, now); err != nil {
			return fmt.Errorf("store: add scim group members: %w", err)
		}
		return nil
	})
}

// StartGroupRemoval opens the ledger of one person leaving one group, in one transaction with the
// removal of the membership row. The three steps join as pending when the person was recorded a member
// (a new removal, so an earlier finished one is cleared) or when no removal of this pair was ever
// recorded (a member whose add never reached Wardyn is still removed). A pair whose last removal
// finished and who has not been added since is a repeat and changes nothing, so an identity provider
// that repeats the request costs nothing, and a removal still pending is resumed.
// The person's sign-in records are narrowed only by a removal it opens or resumes.
func (s PG) StartGroupRemoval(ctx context.Context, groupID, identityID uuid.UUID) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: start group removal: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = startGroupRemoval(ctx, tx, groupID, identityID); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit group removal: %w", err)
	}
	return nil
}

// startGroupRemoval is StartGroupRemoval's work on tx, which the caller commits.
func startGroupRemoval(ctx context.Context, tx Querier, groupID, identityID uuid.UUID) error {
	target := groupID.String()
	tag, err := tx.Exec(ctx, `DELETE FROM scim_group_members WHERE group_id = $1 AND identity_id = $2`, groupID, identityID)
	if err != nil {
		return fmt.Errorf("store: remove group member: %w", err)
	}
	var existing, removal, pending int
	if err = tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT starts_with(step, $4)),
			count(*) FILTER (WHERE state = 'pending' AND NOT starts_with(step, $4))
		FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 AND target = $3`,
		identityID, JobKindGroupRemove, target, JobStepRefusalAudit).Scan(&existing, &removal, &pending); err != nil {
		return fmt.Errorf("store: read group removal ledger: %w", err)
	}
	// A repeat of a finished removal (no membership left to delete, every step done) changes nothing: the
	// record is narrowed only by a removal this call opens or resumes, so a group a later sign-in recorded stays.
	if tag.RowsAffected() > 0 || removal == 0 || pending > 0 {
		// Every record of the person's last sign-ins (principal_groups: their own and each portal's) loses the
		// group, so a grant held through it stops at the run's next credential mint. Only the principal this
		// identity row binds is narrowed: the external id is this identity provider's, and another issuer's
		// sign-in names its own groups. A blank one cannot be told from any group, so it takes them all, as
		// the token step reads it, and marks the record partial: what is left cannot be told complete. Nothing
		// is ever added, and a person with no record keeps none.
		// A removal also clears roles, so no role is left that the narrowed groups no longer show.
		if _, err = tx.Exec(ctx, `
			UPDATE principal_groups p SET groups = COALESCE((
				SELECT jsonb_agg(x) FROM jsonb_array_elements_text(p.groups) AS x
				WHERE btrim(g.external_id) <> '' AND lower(btrim(x)) <> lower(btrim(g.external_id))), '[]'::jsonb),
				truncated = p.truncated OR btrim(g.external_id) = '', roles = NULL
			FROM principal_identities i, scim_groups g
			WHERE i.id = $2 AND g.id = $1 AND p.principal = i.principal AND jsonb_typeof(p.groups) = 'array'`, groupID, identityID); err != nil {
			return fmt.Errorf("store: remove the group from the sign-in record: %w", err)
		}
	}
	if tag.RowsAffected() > 0 && existing > 0 {
		if _, err = tx.Exec(ctx, `DELETE FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 AND target = $3 AND NOT starts_with(step, $4)`,
			identityID, JobKindGroupRemove, target, JobStepRefusalAudit); err != nil {
			return fmt.Errorf("store: reset group removal ledger: %w", err)
		}
	}
	// Ordinary steps open when there are none (a refusal audit row alone does not count) or a recorded membership
	// was removed just now; a finished repeat opens nothing.
	if tag.RowsAffected() > 0 || removal == 0 {
		for _, step := range GroupRemovalSteps {
			if _, err = tx.Exec(ctx, `
				INSERT INTO deprovision_jobs (identity_id, kind, step, target) VALUES ($1, $2, $3, $4)
				ON CONFLICT (identity_id, kind, step, target) DO NOTHING`, identityID, JobKindGroupRemove, step, target); err != nil {
				return fmt.Errorf("store: open group removal ledger: %w", err)
			}
		}
	}
	return nil
}

// ResumeGroupRemoval says whether the sweeper may go on with a removal it selected earlier: true only when
// the pair's ledger still has a pending step and the person is not recorded a member again. It never opens
// a removal or deletes a membership, so a candidate the identity provider added back since it was selected
// is dropped, not removed again. The identity row is locked FOR UPDATE first, in a statement of its own: a
// membership insert's foreign-key check holds that row, so the lock waits for an add in flight to commit
// or roll back. The membership is then read by a second statement, whose snapshot is taken after the lock
// and so sees that add; an add that starts later waits for this transaction, and is ordered after the answer.
func (s PG) ResumeGroupRemoval(ctx context.Context, groupID, identityID uuid.UUID) (bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("store: resume group removal: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM principal_identities WHERE id = $1 FOR UPDATE`, identityID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock identity for group removal: %w", err)
	}
	var resume bool
	if err = tx.QueryRow(ctx, `
		SELECT NOT EXISTS (SELECT 1 FROM scim_group_members WHERE group_id = $1 AND identity_id = $2)
		   AND EXISTS (SELECT 1 FROM deprovision_jobs WHERE identity_id = $2 AND kind = $3 AND target = $4 AND state = 'pending')`,
		groupID, identityID, JobKindGroupRemove, groupID.String()).Scan(&resume); err != nil {
		return false, fmt.Errorf("store: resume group removal: %w", err)
	}
	return resume, tx.Commit(ctx)
}

// GroupRemovalIdentities is every identity a group's deletion must remove as a mover: the recorded
// members, and anyone whose removal from this group is still pending.
func (s PG) GroupRemovalIdentities(ctx context.Context, groupID uuid.UUID) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "list", "group removal identities", `
		SELECT identity_id FROM scim_group_members WHERE group_id = $1
		UNION SELECT identity_id FROM deprovision_jobs WHERE kind = $2 AND target = $3 AND state = 'pending'
		ORDER BY 1`, []any{groupID, JobKindGroupRemove, groupID.String()}, func(r pgx.Row) (uuid.UUID, error) {
		var v uuid.UUID
		return v, r.Scan(&v)
	})
}

// pendingGroupRemovalWhere selects group_remove rows still pending of a person not recorded as a member of
// that group again: one the identity provider added back is not unfinished work, and their next removal
// opens a ledger of its own.
const pendingGroupRemovalWhere = `j.kind = 'group_remove' AND j.state = 'pending'
	AND NOT EXISTS (SELECT 1 FROM scim_group_members m WHERE m.identity_id = j.identity_id AND m.group_id::text = j.target)`

// PendingGroupRemovals is the pendingGroupRemovalWhere removals that no step of the same removal has
// touched for idleFor (a request still working on it is not one the sweeper may race), at most limit. Only
// a person of the given issuer, and of the tenant when one is given and the row records one, is listed,
// and that is decided before the limit: a pending removal of another issuer's person must not fill the batch.
// A removal from a group that no longer exists is listed whatever the person's issuer: the group's delete removed
// them, and no endpoint sees that group again. Only an owed audit row is finished that way: a pair that still has
// a sessions or tokens step pending is listed for its own issuer alone, and stays for an operator otherwise.
func (s PG) PendingGroupRemovals(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]PendingGroupRemoval, error) {
	return collect(ctx, s.Pool, "list", "pending group removals", `
		SELECT DISTINCT j.target::uuid, j.identity_id FROM deprovision_jobs j
		  JOIN principal_identities pi ON pi.id = j.identity_id
		 WHERE `+pendingGroupRemovalWhere+`
		   AND ((pi.issuer = $3 AND ($4::text = '' OR pi.tenant_id = '' OR pi.tenant_id = $4::text))
		        OR (NOT EXISTS (SELECT 1 FROM scim_groups sg WHERE sg.id::text = j.target)
		            AND NOT EXISTS (SELECT 1 FROM deprovision_jobs c WHERE c.identity_id = j.identity_id
		                           AND c.kind = 'group_remove' AND c.target = j.target AND c.state = 'pending'
		                           AND c.step = ANY($5::text[]))))
		   AND NOT EXISTS (SELECT 1 FROM deprovision_jobs x WHERE x.identity_id = j.identity_id
		                  AND x.kind = 'group_remove' AND x.target = j.target
		                  AND x.updated_at > now() - $1::bigint * interval '1 microsecond')
		 ORDER BY 2, 1 LIMIT $2`, []any{idleFor.Microseconds(), limit, issuer, tenant, []string{GroupStepSessions, GroupStepTokens}}, func(r pgx.Row) (PendingGroupRemoval, error) {
		var p PendingGroupRemoval
		return p, r.Scan(&p.GroupID, &p.IdentityID)
	})
}

// GroupRemovalFailures is ListDeprovisionFailures for the pendingGroupRemovalWhere rows, and every owed
// refusal row of a group removal even once the person is a member again, with a recorded error: one row per
// identity and step, with the error of the target touched last. Only a person of the given issuer, and of the
// tenant when one is given and the row records one, is listed, and that is decided before the limit, as
// ListDeprovisionFailures decides it.
func (s PG) GroupRemovalFailures(ctx context.Context, issuer, tenant string, limit int) ([]DeprovisionFailure, error) {
	return collect(ctx, s.Pool, "list", "group removal failures", `
		SELECT j.identity_id, j.kind, j.step, (array_agg(j.last_error ORDER BY j.updated_at DESC))[1]
		  FROM deprovision_jobs j JOIN principal_identities pi ON pi.id = j.identity_id
		 WHERE (`+pendingGroupRemovalWhere+`
		        OR (j.kind = 'group_remove' AND j.state = 'pending' AND starts_with(j.step, $2))) AND j.last_error <> ''
		   AND pi.issuer = $3 AND ($4::text = '' OR pi.tenant_id = '' OR pi.tenant_id = $4::text)
		 GROUP BY j.identity_id, j.kind, j.step
		 ORDER BY min(j.created_at), j.identity_id, j.step LIMIT $1`, []any{limit, JobStepRefusalAudit, issuer, tenant}, func(r pgx.Row) (DeprovisionFailure, error) {
		var f DeprovisionFailure
		return f, r.Scan(&f.IdentityID, &f.Kind, &f.Step, &f.LastError)
	})
}

// DeleteScimGroup removes the group row, or answers ErrNotFound. The row is locked FOR UPDATE first, so a member
// add in flight (AddScimGroupMembers) commits before the check below and a later one finds no group. The delete is
// refused with ErrGroupRemovalOwed, and nothing changes, while any member of any issuer is still recorded or any
// removal from the group has its sessions or tokens step pending: the caller cuts those people first (as a mover,
// another issuer's included) and asks again. So the group never goes while someone it held still has access
// through it. A pending audit step does not hold the delete; its row follows.
func (s PG) DeleteScimGroup(ctx context.Context, id uuid.UUID) error {
	return s.inTx(ctx, func(q Querier) error {
		var one int
		err := q.QueryRow(ctx, `SELECT 1 FROM scim_groups WHERE id = $1 FOR UPDATE`, id).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock scim group for its delete: %w", err)
		}
		var owed bool
		if err := q.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM scim_group_members WHERE group_id = $1)
			    OR EXISTS (SELECT 1 FROM deprovision_jobs WHERE kind = $2 AND target = $3 AND state = 'pending'
			               AND step = ANY($4::text[]))`,
			id, JobKindGroupRemove, id.String(), []string{GroupStepSessions, GroupStepTokens}).Scan(&owed); err != nil {
			return fmt.Errorf("store: read what a scim group delete still owes: %w", err)
		}
		if owed {
			return ErrGroupRemovalOwed
		}
		if _, err := q.Exec(ctx, `DELETE FROM scim_groups WHERE id = $1`, id); err != nil {
			return fmt.Errorf("store: delete scim group: %w", err)
		}
		return nil
	})
}
