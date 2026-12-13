// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The store half of leaver deprovisioning: the SCIM projection on an identity row, the suspension
// and reactivation transactions, and the durable step ledger (migration 0127).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrIdentityPurged is a reactivation's refusal: a purged identity is a permanent tombstone.
var ErrIdentityPurged = errors.New("store: identity purged")

// ErrScimExternalIDConflict is an identity update's refusal when the locked row already holds a different SCIM
// externalId: the id is set once and never changes. Nothing is written.
var ErrScimExternalIDConflict = errors.New("store: identity already holds another scim external id")

// ErrIdentityBindingMismatch is a sign-in's refusal when the identity it names is already bound to
// another principal: issuing its session under the new one would leave it outside the identity's
// deactivation and epoch checks. Nothing is written.
var ErrIdentityBindingMismatch = errors.New("store: identity bound to another principal")

// ErrSuperseded is a write bound to one occurrence of leaver work that found a newer one in its place: a
// ledger write naming its row's id (JobKey.ID) whose row a reopened group removal replaced, or a sweeper's
// resumed suspension (SuspendPlan.ResumeOf) of an identity reactivated or suspended again since. Nothing
// is written.
var ErrSuperseded = errors.New("store: a newer occurrence replaced the one this write was bound to")

// Job kinds and the one step name every kind shares.
const (
	JobKindSuspend = "suspend"
	// JobStepCutoff is step 1 of a suspension: the cutoff, the deactivation and the epoch bump.
	JobStepCutoff = "cutoff"
)

// IdentityUpdate is one SCIM write to an identity row. A projection update never touches a binding
// column; ExternalID is set only when the caller has already checked it against the binding.
type IdentityUpdate struct {
	ExternalID string
	UserName   string
	Emails     []string
	// PrimaryEmail is the address the identity provider names as the person's own, when it names one: it is
	// recorded as an alias and becomes email_lower, so the SCIM reply and the next read show it. The address it
	// replaces stays an alias (every write of email_lower records one), and the next sign-in records the email
	// it carries. Empty leaves email_lower as the Emails loop leaves it.
	PrimaryEmail string
	// Reactivate clears the deactivation and the purge schedule on the identity and on every row
	// bound to the same principal. A purged identity is ErrIdentityPurged.
	Reactivate bool
	// PeoplePrincipals are the people rows whose deactivation a reactivation clears.
	PeoplePrincipals []string
	// Suspend begins the suspension in the projection's own transaction: an active identity is deactivated and
	// its cutoff step is left pending on the ledger, so a crash after the commit still leaves the identity cut
	// and the rest of the suspension for the sweeper. The caller runs the suspension itself after the commit.
	Suspend bool
}

// SuspendPlan is what step 1 of a suspension writes, all in one transaction.
type SuspendPlan struct {
	IdentityID uuid.UUID
	// Principal is the principal IdentityID's row bound when the plan was made ("" for none). A row that
	// binds another under the suspension's lock is ErrIdentityRebound, and nothing is written.
	Principal string
	// Principals are the principals whose identity rows are deactivated with IdentityID's and whose
	// people rows get deactivated_at.
	Principals []string
	// CutoffSubs are every sub and email form a session cutoff is written for.
	CutoffSubs []string
	// PurgeAfter schedules the automatic purge that long after the deactivation. Zero schedules
	// none; an earlier schedule is kept.
	PurgeAfter time.Duration
	// PurgePrincipals are the principals whose identity rows the purge is scheduled for with IdentityID's:
	// the person's own. A row of Principals not among them is deactivated and never scheduled.
	PurgePrincipals []string
	// PendingJobs are added as pending ledger rows in the same transaction, so a crash after the
	// commit still leaves the rest of the suspension for the sweeper. Existing rows are kept.
	PendingJobs []JobKey
	// Partial is why the plan names only some of the person's forms. The cutoff step then stays pending
	// with it as its last error, so a later plan with every form runs step 1 again, and no purge is
	// scheduled.
	Partial string
	// OwedAudit are refusal-audit ledger rows (JobStepRefusalAudit) written pending in the same transaction,
	// reopened if they exist, so the cut never commits without the obligation to write its refusal row.
	OwedAudit []JobKey
	// ResumeOf is set by the sweeper's resume of a suspension it selected: the deactivated_at the identity
	// row had then. Step 1 runs only while the row still has it; a row reactivated since (none) or suspended
	// again (another) is ErrSuperseded, so an old resume never deactivates a reactivated person again.
	ResumeOf *time.Time
	// PortalLifecycle marks the suspension as a portal person's: the transaction first sets the portal
	// lifecycle marker that the principal_identities trigger requires for a purge deadline, and the same
	// transaction deletes the portal grants of every principal it deactivates, so a lookup of one of their
	// grants misses on every path. Without it a suspension that schedules a purge for a portal person is
	// refused by that trigger.
	PortalLifecycle bool
}

// SuspendResult is step 1's outcome. WasActive says the identity was active before it, so this
// was a new suspension and not the repair of an old one.
type SuspendResult struct {
	WasActive bool
	Epoch     int64
	// DeactivatedAt is the deactivated_at this step left on the identity row: the one it stamped, or the earlier
	// one it kept.
	DeactivatedAt time.Time
}

// DeprovisionJob is one row of the step ledger.
type DeprovisionJob struct {
	// ID is the row's own id. A group removal opened again replaces its rows, so a new id is a new occurrence.
	ID         uuid.UUID
	IdentityID uuid.UUID
	Kind       string
	Step       string
	Target     string
	Done       bool
	Attempts   int
	LastError  string
	Detail     map[string]int
	// EventID and EventAt are the id and time of the audit event this obligation writes, pinned by the
	// first attempt (PinDeprovisionEvent) so every replay is the same event. Zero until pinned.
	EventID uuid.UUID
	EventAt time.Time
}

// JobKey names a ledger row within one identity and kind. ID, when set, is the row's own id
// (DeprovisionJob.ID): a finish or a failure then applies to that occurrence only, and one whose row a newer
// occurrence replaced is ErrSuperseded.
//
// Claim is the ownership handle a kill claim returned (KillClaim.ClaimID), zero for a worker that holds none: a
// finish or a failure of a named row applies only while the row's claim is exactly this one (none for none), so a
// worker whose claim was taken over, or released, cannot finish or mark the successor's row.
type JobKey struct {
	Step, Target string
	ID           uuid.UUID
	Claim        uuid.UUID
}

func (k JobKey) claim() *uuid.UUID {
	if k.Claim == uuid.Nil {
		return nil
	}
	return &k.Claim
}

// occurrence is k.ID as a statement argument: nil, which matches any row, when k names no occurrence.
func (k JobKey) occurrence() *uuid.UUID {
	if k.ID == uuid.Nil {
		return nil
	}
	return &k.ID
}

// LeaverStore is optional, like PrincipalIdentityStore: callers type-assert it.
type LeaverStore interface {
	GetIdentity(ctx context.Context, id uuid.UUID) (PrincipalIdentity, error)
	SearchIdentities(ctx context.Context, issuer, tenant, attr, value string, limit int) ([]PrincipalIdentity, error)
	IdentitiesByAlias(ctx context.Context, issuer, valueLower string) ([]PrincipalIdentity, error)
	IdentityAliasValues(ctx context.Context, id uuid.UUID) ([]string, error)
	CreateScimIdentity(ctx context.Context, issuer, tenantID, objectID string, u IdentityUpdate, now time.Time) (PrincipalIdentity, bool, error)
	ApplyIdentityUpdate(ctx context.Context, id uuid.UUID, u IdentityUpdate, now time.Time) (PrincipalIdentity, error)
	SuspendIdentity(ctx context.Context, p SuspendPlan) (SuspendResult, error)
	ListNonTerminalRunsBy(ctx context.Context, createdBy string) ([]types.AgentRun, error)
	EnsureDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string, keys []JobKey) error
	ListDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string) ([]DeprovisionJob, error)
	FinishDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, detail map[string]int) error
	FailDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, cause error) error
	ReopenDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey) error
	// PinDeprovisionEvent stores id and at on a row that has none and returns what the row holds, so two
	// writers of one obligation agree on the event.
	PinDeprovisionEvent(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, id uuid.UUID, at time.Time) (uuid.UUID, time.Time, error)
	MarkIdentityPurged(ctx context.Context, id uuid.UUID, requireDue bool, issuer, tenant string) (bool, error)
	PurgeDueIdentities(ctx context.Context, issuer, tenant string, limit int) ([]DueIdentity, error)
	PendingLeavers(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]PendingLeaver, error)
	PendingRefusalAudits(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]PendingRefusalAudit, error)
	DeleteUserSubjectRows(ctx context.Context, id uuid.UUID, principals, emails []string) (UserSubjectRowsDeleted, error)
	HeldEmails(ctx context.Context, id uuid.UUID, principals, emails []string) ([]string, error)
	ListDeactivatedIdentities(ctx context.Context, issuer, tenant string, limit int) ([]PrincipalIdentity, error)
	ListDeprovisionFailures(ctx context.Context, issuer, tenant string, limit int) ([]DeprovisionFailure, error)
}

var _ LeaverStore = PG{}

// SearchIdentities attrs, as SCIM spells them.
const (
	SearchExternalID = "externalId"
	SearchUserName   = "userName"
	SearchEmail      = "emails.value"
)

// SearchIdentities is the identity rows a SCIM filter `attr eq value` selects under issuer and tenant,
// at most limit. externalId matches the SCIM projection or the bound object id; userName and
// emails.value match the projection, the login email and every alias the identity has been seen under.
// The tenant rule is the by-id read's, applied before the limit: an empty tenant selects every row of
// the issuer, and a row with no tenant recorded matches any tenant.
//
// Each way of matching is its own indexable arm of a UNION: an OR between a column test and an alias
// sub-select would leave Postgres no index to use and scan every identity under the issuer.
func (s PG) SearchIdentities(ctx context.Context, issuer, tenant, attr, value string, limit int) ([]PrincipalIdentity, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	var arms string
	switch attr {
	case SearchExternalID:
		arms = `SELECT id FROM principal_identities WHERE issuer = $1 AND lower(scim_external_id) = $2
			UNION SELECT id FROM principal_identities WHERE issuer = $1 AND object_id = $2`
	case SearchUserName:
		arms = `SELECT id FROM principal_identities WHERE issuer = $1 AND lower(scim_user_name) = $2
			UNION SELECT identity_id FROM principal_identity_aliases WHERE value_lower = $2`
	case SearchEmail:
		arms = `SELECT id FROM principal_identities WHERE issuer = $1 AND email_lower = $2
			UNION SELECT identity_id FROM principal_identity_aliases WHERE kind = 'email' AND value_lower = $2`
	default:
		return nil, fmt.Errorf("store: search identities: unknown attribute %q", attr)
	}
	return collect(ctx, s.Pool, "search", "principal identities", `SELECT `+principalIdentityCols+`
		FROM principal_identities WHERE issuer = $1 AND ($4::text = '' OR tenant_id = '' OR tenant_id = $4::text)
		AND id IN (`+arms+`) ORDER BY created_at, id LIMIT $3`,
		[]any{issuer, v, limit, tenant}, scanPrincipalIdentity)
}

// IdentitiesByAlias is the rows under issuer that have no object id and were seen under valueLower
// as an email or a userName: the removal-only link a SCIM user with no object-id match falls to.
func (s PG) IdentitiesByAlias(ctx context.Context, issuer, valueLower string) ([]PrincipalIdentity, error) {
	return collect(ctx, s.Pool, "list", "principal identities by alias", `SELECT `+principalIdentityCols+`
		FROM principal_identities WHERE issuer = $1 AND object_id = '' AND id IN (
			SELECT id FROM principal_identities WHERE issuer = $1 AND email_lower = $2
			UNION SELECT identity_id FROM principal_identity_aliases WHERE value_lower = $2)
		ORDER BY created_at, id`, []any{issuer, valueLower}, scanPrincipalIdentity)
}

// GetIdentity is the row stored under id, or ErrNotFound.
func (s PG) GetIdentity(ctx context.Context, id uuid.UUID) (PrincipalIdentity, error) {
	return scanPrincipalIdentity(s.Pool.QueryRow(ctx, `SELECT `+principalIdentityCols+` FROM principal_identities WHERE id = $1`, id))
}

// IdentityAliasValues is every alias value (email and userName) the identity has been seen under,
// sorted.
func (s PG) IdentityAliasValues(ctx context.Context, id uuid.UUID) ([]string, error) {
	return collect(ctx, s.Pool, "list", "identity aliases", `SELECT DISTINCT value_lower FROM principal_identity_aliases
		WHERE identity_id = $1 ORDER BY value_lower`, []any{id}, func(r pgx.Row) (string, error) {
		var v string
		return v, r.Scan(&v)
	})
}

// CreateScimIdentity records a SCIM user as an identity row with no principal, keyed by the object
// id, or finds the row already holding it (created=false). The first sign-in binds the principal.
func (s PG) CreateScimIdentity(ctx context.Context, issuer, tenantID, objectID string, u IdentityUpdate, now time.Time) (PrincipalIdentity, bool, error) {
	if issuer == "" || objectID == "" {
		return PrincipalIdentity{}, false, errors.New("store: scim identity needs an issuer and an object id")
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return PrincipalIdentity{}, false, fmt.Errorf("store: create scim identity: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id uuid.UUID
	created := true
	err = tx.QueryRow(ctx, `
		INSERT INTO principal_identities (principal, issuer, tenant_id, object_id, created_at)
		VALUES (NULL, $1, $2, $3, $4) ON CONFLICT DO NOTHING RETURNING id`, issuer, tenantID, objectID, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		created = false
		err = tx.QueryRow(ctx, `SELECT id FROM principal_identities WHERE issuer = $1 AND tenant_id = $2 AND object_id = $3`,
			issuer, tenantID, objectID).Scan(&id)
	}
	if err != nil {
		return PrincipalIdentity{}, false, fmt.Errorf("store: create scim identity: %w", err)
	}
	out, err := applyIdentityUpdateTx(ctx, tx, id, u, now)
	if err != nil {
		return PrincipalIdentity{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return PrincipalIdentity{}, false, fmt.Errorf("store: commit scim identity: %w", err)
	}
	return out, created, nil
}

// ApplyIdentityUpdate applies u to the identity in one transaction: the projection, then the
// reactivation when asked. A purged identity refuses a reactivation and nothing else changes.
func (s PG) ApplyIdentityUpdate(ctx context.Context, id uuid.UUID, u IdentityUpdate, now time.Time) (PrincipalIdentity, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return PrincipalIdentity{}, fmt.Errorf("store: update identity: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := applyIdentityUpdateTx(ctx, tx, id, u, now)
	if err != nil {
		return PrincipalIdentity{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return PrincipalIdentity{}, fmt.Errorf("store: commit identity update: %w", err)
	}
	return out, nil
}

func applyIdentityUpdateTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, u IdentityUpdate, now time.Time) (PrincipalIdentity, error) {
	row, err := scanPrincipalIdentity(tx.QueryRow(ctx, `SELECT `+principalIdentityCols+` FROM principal_identities WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return PrincipalIdentity{}, err
	}
	if u.Reactivate && row.PurgedAt != nil {
		return PrincipalIdentity{}, ErrIdentityPurged
	}
	// The immutability check reads the row this transaction holds locked, so two first links race to one id.
	if u.ExternalID != "" && row.ScimExternalID != "" && !strings.EqualFold(row.ScimExternalID, u.ExternalID) {
		return PrincipalIdentity{}, ErrScimExternalIDConflict
	}
	if u.ExternalID != "" && row.ScimExternalID == "" {
		if _, err = tx.Exec(ctx, `UPDATE principal_identities SET scim_external_id = $2 WHERE id = $1`, id, u.ExternalID); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: set scim external id: %w", err)
		}
	}
	if name := strings.ToLower(strings.TrimSpace(u.UserName)); name != "" {
		if _, err = tx.Exec(ctx, `UPDATE principal_identities SET scim_user_name = $2 WHERE id = $1`, id, strings.TrimSpace(u.UserName)); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: set scim user name: %w", err)
		}
		if err = upsertScimAlias(ctx, tx, id, "user_name", name, now); err != nil {
			return PrincipalIdentity{}, err
		}
	}
	for _, e := range u.Emails {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if err = upsertScimAlias(ctx, tx, id, "email", e, now); err != nil {
			return PrincipalIdentity{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE principal_identities SET email_lower = $2 WHERE id = $1 AND email_lower = ''`, id, e); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: set identity email: %w", err)
		}
	}
	if e := strings.ToLower(strings.TrimSpace(u.PrimaryEmail)); e != "" {
		if err = upsertScimAlias(ctx, tx, id, "email", e, now); err != nil {
			return PrincipalIdentity{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE principal_identities SET email_lower = $2 WHERE id = $1`, id, e); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: set identity email: %w", err)
		}
	}
	if u.Reactivate {
		if _, err = tx.Exec(ctx, `
			UPDATE principal_identities SET deactivated_at = NULL, purge_after = NULL
			 WHERE purged_at IS NULL AND (id = $1 OR ($2 <> '' AND principal = $2))`, id, row.Principal); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: reactivate identity: %w", err)
		}
		if _, err = tx.Exec(ctx, `UPDATE people SET deactivated_at = NULL WHERE principal = ANY($1::text[])`,
			nonEmptyStrings(append([]string{row.Principal}, u.PeoplePrincipals...))); err != nil {
			return PrincipalIdentity{}, fmt.Errorf("store: reactivate person: %w", err)
		}
	}
	if u.Suspend && !u.Reactivate && row.PurgedAt == nil && row.DeactivatedAt == nil {
		if err = beginSuspensionTx(ctx, tx, id); err != nil {
			return PrincipalIdentity{}, err
		}
	}
	return scanPrincipalIdentity(tx.QueryRow(ctx, `SELECT `+principalIdentityCols+` FROM principal_identities WHERE id = $1`, id))
}

// CutoffPendingMsg is the last error of a cutoff step that a projection's transaction left pending for the
// suspension's own first step to finish.
const CutoffPendingMsg = "the suspension's first step is not yet run"

// beginSuspensionTx deactivates the locked, active identity id and records its cutoff step as pending, as the
// first step of SuspendIdentity does for an active identity, without the session cut: that step runs again
// against the plan the caller or the sweeper makes, and finishes the step.
func beginSuspensionTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	if _, err := tx.Exec(ctx, `DELETE FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 AND NOT starts_with(step, $3)`,
		id, JobKindSuspend, JobStepRefusalAudit); err != nil {
		return fmt.Errorf("store: reset deprovision jobs: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE principal_identities SET deactivated_at = clock_timestamp(), authority_epoch = authority_epoch + 1
		 WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: deactivate identity: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO deprovision_jobs (identity_id, kind, step, target, state, attempts, last_error)
		VALUES ($1, $2, $3, '', 'pending', 0, $4)
		ON CONFLICT (identity_id, kind, step, target) DO UPDATE
		   SET state = 'pending', last_error = EXCLUDED.last_error, updated_at = now()`,
		id, JobKindSuspend, JobStepCutoff, CutoffPendingMsg); err != nil {
		return fmt.Errorf("store: record cutoff step: %w", err)
	}
	return nil
}

func upsertScimAlias(ctx context.Context, tx pgx.Tx, id uuid.UUID, kind, value string, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO principal_identity_aliases (identity_id, kind, value_lower, source, first_seen, last_seen)
		VALUES ($1, $2, $3, 'scim', $4, $4)
		ON CONFLICT (identity_id, kind, value_lower) DO UPDATE SET last_seen = EXCLUDED.last_seen`, id, kind, value, now); err != nil {
		return fmt.Errorf("store: record %s alias: %w", kind, err)
	}
	return nil
}

func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// CutoffDetailBound is the cutoff step's detail key that says whether the plan's identity row was bound to
// a principal (1) or not (0).
const CutoffDetailBound = "principal_bound"

// JobStepRefusalAudit prefixes the ledger step that owes a refused step's person.deprovision row
// (JobStepRefusalAudit + outcome + "/" + reason): pending until the row is durably accepted. No reset of
// a ledger deletes it, so a resolution, a completion or a new reason never loses the row.
const JobStepRefusalAudit = "refusal_audit/"

// RefusalAuditOwedMsg is the last error of a ledger row that owes a refusal's audit row.
const RefusalAuditOwedMsg = "the refusal's audit row is not yet written"

// ErrIdentityRebound is a SuspendPlan made before a sign-in bound the identity row: its forms miss the
// newly bound principal, so the caller reads the row again and makes a new plan.
var ErrIdentityRebound = errors.New("store: the identity was bound since the suspension was planned")

// beginSuspend opens step 1's transaction, with the portal lifecycle marker set first for a portal person's
// suspension.
func (s PG) beginSuspend(ctx context.Context, p SuspendPlan) (pgx.Tx, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("store: suspend identity: %w", err)
	}
	if p.PortalLifecycle {
		if err = markPortalLifecycle(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
	}
	return tx, nil
}

// deactivateSuspended deactivates the identity rows of a suspension and, for a portal person's, deletes the
// portal grants of the same principals in the same transaction.
func deactivateSuspended(ctx context.Context, tx pgx.Tx, p SuspendPlan, principals []string, purgeAfter time.Duration) error {
	if _, err := tx.Exec(ctx, `
		WITH unrecorded AS (
			UPDATE deprovision_jobs SET detail = detail - 'deactivated_at_us'
			 WHERE kind = 'suspend' AND step = 'cutoff' AND target = '' AND identity_id IN (
			       SELECT id FROM principal_identities WHERE (id = $1 OR principal = ANY($2::text[])) AND deactivated_at IS NULL))
		UPDATE principal_identities
		   SET deactivated_at = COALESCE(deactivated_at, clock_timestamp()), authority_epoch = authority_epoch + 1,
		       purge_after = COALESCE(purge_after, CASE WHEN $3::bigint > 0 AND (id = $1 OR principal = ANY($4::text[]))
		                                           THEN clock_timestamp() + $3::bigint * interval '1 microsecond' END)
		 WHERE id = $1 OR principal = ANY($2::text[])`, p.IdentityID, principals, purgeAfter.Microseconds(), nonEmptyStrings(p.PurgePrincipals)); err != nil {
		return fmt.Errorf("store: deactivate identities: %w", err)
	}
	if p.PortalLifecycle {
		if _, err := tx.Exec(ctx, `DELETE FROM portal_grants WHERE id IN (SELECT id FROM portal_grants WHERE principal = ANY($1::text[]) ORDER BY id FOR UPDATE)`, principals); err != nil {
			return fmt.Errorf("store: delete portal grants: %w", err)
		}
	}
	return nil
}

// SuspendIdentity is step 1 of a suspension, one transaction. It takes every row it will change
// FOR UPDATE, in id order (so a sign-in holding one of them finishes first or is refused), writes
// the session cutoff for every sub and email form, deactivates the identity rows and bumps their
// authority epoch, stamps the people rows, records the step done (pending under a Partial plan) and the
// plan's pending steps. A
// suspension of an active identity first clears the ledger of any earlier one. Another row it deactivates
// keeps its ledger, less that ledger's record of a deactivation.
func (s PG) SuspendIdentity(ctx context.Context, p SuspendPlan) (SuspendResult, error) {
	tx, err := s.beginSuspend(ctx, p)
	if err != nil {
		return SuspendResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	principals := nonEmptyStrings(p.Principals)
	purgeAfter := p.PurgeAfter
	if p.Partial != "" {
		purgeAfter = 0
	}
	rows, err := tx.Query(ctx, `
		SELECT id, deactivated_at, COALESCE(principal, '') FROM principal_identities
		 WHERE id = $1 OR principal = ANY($2::text[]) ORDER BY id FOR UPDATE`, p.IdentityID, principals)
	if err != nil {
		return SuspendResult{}, fmt.Errorf("store: lock identities: %w", err)
	}
	var res SuspendResult
	found := false
	for rows.Next() {
		var id uuid.UUID
		var deactivated *time.Time
		var bound string
		if err = rows.Scan(&id, &deactivated, &bound); err != nil {
			rows.Close()
			return SuspendResult{}, fmt.Errorf("store: lock identities: %w", err)
		}
		if id == p.IdentityID {
			found, res.WasActive = true, deactivated == nil
			if bound != p.Principal {
				rows.Close()
				return SuspendResult{}, ErrIdentityRebound
			}
			if p.ResumeOf != nil && (deactivated == nil || !deactivated.Equal(*p.ResumeOf)) {
				rows.Close()
				return SuspendResult{}, ErrSuperseded
			}
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return SuspendResult{}, fmt.Errorf("store: lock identities: %w", err)
	}
	if !found {
		return SuspendResult{}, ErrNotFound
	}
	// A sign-in that held a row finished before this, so the cut below draws a greater revocation
	// sequence than the one its cookie recorded. The same statement drops the record of an earlier deactivation
	// from the ledger of each row it deactivates: the identity's own is reset and recorded again below, and another
	// row's is otherwise kept, so a tail bound to that earlier deactivation closes no step a pass bound to this one
	// may have worked, also once the person is active again (FinishSuspensionJobAt). Recording this deactivation
	// there instead would prove it that row's own suspension's (ownSuspension).
	if err = deactivateSuspended(ctx, tx, p, principals, purgeAfter); err != nil {
		return SuspendResult{}, err
	}
	cutoffSubs := nonEmptyStrings(p.CutoffSubs)
	if _, err = tx.Exec(ctx, `UPDATE people SET deactivated_at = COALESCE(deactivated_at, clock_timestamp()) WHERE principal = ANY($1::text[])`,
		principals); err != nil {
		return SuspendResult{}, fmt.Errorf("store: deactivate person: %w", err)
	}
	if res.WasActive {
		if _, err = tx.Exec(ctx, `DELETE FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 AND NOT starts_with(step, $3)`,
			p.IdentityID, JobKindSuspend, JobStepRefusalAudit); err != nil {
			return SuspendResult{}, fmt.Errorf("store: reset deprovision jobs: %w", err)
		}
	}
	// The cutoff step also records the deactivated_at this suspension leaves on the identity: the purge's
	// proof that the identity's current deactivation is its own (ownSuspension).
	bound := 0
	if p.Principal != "" {
		bound = 1
	}
	detail, _ := json.Marshal(map[string]int{"sessions_cut": len(cutoffSubs), CutoffDetailBound: bound})
	if _, err = tx.Exec(ctx, `
		INSERT INTO deprovision_jobs (identity_id, kind, step, target, state, attempts, last_error, detail)
		VALUES ($1, $2, $3, '', CASE WHEN $5 = '' THEN 'done' ELSE 'pending' END, 1, $5, $4::jsonb || jsonb_build_object('deactivated_at_us',
		        (SELECT (extract(epoch FROM i.deactivated_at) * 1000000)::bigint FROM principal_identities i WHERE i.id = $1)))
		ON CONFLICT (identity_id, kind, step, target) DO UPDATE
		   SET state = EXCLUDED.state, attempts = deprovision_jobs.attempts + 1, last_error = EXCLUDED.last_error,
		       detail = EXCLUDED.detail, updated_at = now()`,
		p.IdentityID, JobKindSuspend, JobStepCutoff, detail, p.Partial); err != nil {
		return SuspendResult{}, fmt.Errorf("store: record cutoff step: %w", err)
	}
	for _, k := range p.PendingJobs {
		if _, err = tx.Exec(ctx, `
			INSERT INTO deprovision_jobs (identity_id, kind, step, target) VALUES ($1, 'suspend', $2, $3)
			ON CONFLICT (identity_id, kind, step, target) DO NOTHING`, p.IdentityID, k.Step, k.Target); err != nil {
			return SuspendResult{}, fmt.Errorf("store: record pending suspension step: %w", err)
		}
	}
	for _, k := range p.OwedAudit {
		if _, err = tx.Exec(ctx, `
			INSERT INTO deprovision_jobs (identity_id, kind, step, target, state, attempts, last_error) VALUES ($1, 'suspend', $2, $3, 'pending', 1, $4)
			ON CONFLICT (identity_id, kind, step, target) DO UPDATE
			   SET state = 'pending', attempts = deprovision_jobs.attempts + 1, last_error = EXCLUDED.last_error,
			       audit_event_id = NULL, audit_event_at = NULL, updated_at = now()`, p.IdentityID, k.Step, k.Target, RefusalAuditOwedMsg); err != nil {
			return SuspendResult{}, fmt.Errorf("store: record owed refusal row: %w", err)
		}
	}
	// The cut goes last: the exclusive revocation-order lock it takes holds every sign-in and mint
	// (ReadRevocationSeq's shared lock) until this commits, so it is taken after the other writes.
	// Every row this transaction locks is taken before it, so no holder of the shared lock waits on them.
	if len(cutoffSubs) > 0 {
		if err = LockRevocationOrder(ctx, tx); err != nil {
			return SuspendResult{}, err
		}
	}
	for _, sub := range cutoffSubs {
		if _, err = tx.Exec(ctx, `
			INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ($1, clock_timestamp())
			ON CONFLICT (sub) DO UPDATE SET revoked_at = EXCLUDED.revoked_at`, sub); err != nil {
			return SuspendResult{}, fmt.Errorf("store: session cutoff: %w", err)
		}
		if err = endCLISessionsOf(ctx, tx, sub, types.CLISessionEndRevoked); err != nil {
			return SuspendResult{}, err
		}
	}
	if err = tx.QueryRow(ctx, `SELECT authority_epoch, deactivated_at FROM principal_identities WHERE id = $1`, p.IdentityID).Scan(&res.Epoch, &res.DeactivatedAt); err != nil {
		return SuspendResult{}, fmt.Errorf("store: read authority epoch: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return SuspendResult{}, fmt.Errorf("store: commit suspension: %w", err)
	}
	return res, nil
}

// ListNonTerminalRunsBy is createdBy's runs that have not ended.
func (s PG) ListNonTerminalRunsBy(ctx context.Context, createdBy string) ([]types.AgentRun, error) {
	return collect(ctx, s.Pool, "list", "runs by creator", `SELECT `+runCols+` FROM agent_runs
		WHERE created_by = $1 AND state = ANY($2) ORDER BY created_at, id`,
		[]any{createdBy, nonTerminalStateNames()}, scanRun)
}

// EnsureDeprovisionJobs adds each key as a pending ledger row, leaving rows that exist as they are.
func (s PG) EnsureDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string, keys []JobKey) error {
	for _, k := range keys {
		if _, err := s.Pool.Exec(ctx, `
			INSERT INTO deprovision_jobs (identity_id, kind, step, target) VALUES ($1, $2, $3, $4)
			ON CONFLICT (identity_id, kind, step, target) DO NOTHING`, identityID, kind, k.Step, k.Target); err != nil {
			return fmt.Errorf("store: ensure deprovision job: %w", err)
		}
	}
	return nil
}

// ListDeprovisionJobs is the ledger of one identity and kind, oldest first.
func (s PG) ListDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string) ([]DeprovisionJob, error) {
	return collect(ctx, s.Pool, "list", "deprovision jobs", `
		SELECT id, identity_id, kind, step, target, state = 'done', attempts, last_error, detail, audit_event_id, audit_event_at
		  FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 ORDER BY created_at, step, target`,
		[]any{identityID, kind}, func(r pgx.Row) (DeprovisionJob, error) {
			var j DeprovisionJob
			var raw []byte
			var eventID *uuid.UUID
			var eventAt *time.Time
			if err := r.Scan(&j.ID, &j.IdentityID, &j.Kind, &j.Step, &j.Target, &j.Done, &j.Attempts, &j.LastError, &raw, &eventID, &eventAt); err != nil {
				return DeprovisionJob{}, err
			}
			if eventID != nil && eventAt != nil {
				j.EventID, j.EventAt = *eventID, *eventAt
			}
			_ = json.Unmarshal(raw, &j.Detail)
			return j, nil
		})
}

// FinishDeprovisionJob marks a step done, storing the counts it produced. A step with the named row id (a portal
// step) is done only once the audit event its row pinned is in the shared audit table, in the same statement, which
// also drops the pinned payload; a row a later occurrence replaced is ErrSuperseded.
func (s PG) FinishDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, detail map[string]int) error {
	return s.finishJob(ctx, identityID, kind, k, detail, nil, k.ID != uuid.Nil)
}

// ErrReceiptNotStored is a portal step's finish refused because the audit event its row pinned is not in the shared
// audit table: the step stays pending, and any replica's retry writes the same event.
var ErrReceiptNotStored = errors.New("store: the step's pinned audit event is not in the shared audit table")

// leaseRanOutSQL is true of a row whose kill claim has run out its lease, for a caller that names no claim of its own.
// Only a failure uses it: recording that an attempt failed before it acquired a claim changes nothing a claim guards.
// A finish never does, since an expired lease says nothing about whether the dead worker's kill was applied.
var leaseRanOutSQL = fmt.Sprintf(`($7::uuid IS NULL AND kill_claim_id IS NOT NULL AND kill_claimed_at <= now() - make_interval(secs => %d))`, int(KillClaimLease.Seconds()))

// finishJob is the done write of a step. Named by row id, it needs the pinned event stored (matched by id and time)
// and clears the pinned payload; with at, it also needs the suspension to be the identity's current one. strict says
// whether no row is ErrSuperseded.
func (s PG) finishJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, detail map[string]int, at *time.Time, strict bool) error {
	if detail == nil {
		detail = map[string]int{}
	}
	raw, _ := json.Marshal(detail)
	args := []any{identityID, kind, k.Step, k.Target, raw, k.occurrence(), k.claim()}
	current := ""
	if at != nil {
		current = " AND " + suspensionCurrentSQL("$8")
		args = append(args, *at)
	}
	var found, done, lost, open int
	err := s.Pool.QueryRow(ctx, `
		WITH j AS (SELECT id, state = 'pending' AS pending,
		                  ($6::uuid IS NULL OR audit_event_id IS NULL OR EXISTS (SELECT 1 FROM audit_events a WHERE a.id = audit_event_id AND a.time = audit_event_at)) AS stored,
		                  (kill_claim_id IS NOT DISTINCT FROM $7::uuid AND ($7::uuid IS NOT NULL OR kill_from IS NULL)) AS owned
		             FROM deprovision_jobs
		            WHERE identity_id = $1 AND kind = $2 AND step = $3 AND target = $4 AND ($6::uuid IS NULL OR id = $6)`+current+` FOR UPDATE),
		     u AS (UPDATE deprovision_jobs d SET state = 'done', attempts = attempts + 1, last_error = '', detail = $5,
		                  audit_event_payload = CASE WHEN $6::uuid IS NULL THEN d.audit_event_payload END, updated_at = now()
		            FROM j WHERE d.id = j.id AND j.pending AND j.stored AND j.owned RETURNING 1)
		SELECT (SELECT count(*) FROM j), (SELECT count(*) FROM u), (SELECT count(*) FROM j WHERE NOT owned), (SELECT count(*) FROM j WHERE pending)`, args...).Scan(&found, &done, &lost, &open)
	if err != nil {
		return fmt.Errorf("store: finish deprovision job: %w", err)
	}
	switch {
	case found == 0 && strict:
		return ErrSuperseded
	case lost > 0:
		return ErrKillHeld
	case open > 0 && done == 0:
		return ErrReceiptNotStored
	}
	return nil
}

// FailDeprovisionJob records a failed attempt and leaves the step pending.
func (s PG) FailDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, cause error) error {
	msg := cause.Error()
	if len(msg) > 512 {
		msg = strings.ToValidUTF8(msg[:512], "")
	}
	// A row named by its id is marked only while it is pending and the failing attempt owns it (finishJob), so a
	// worker that lost its claim, or one that failed after the row was finished, writes nothing.
	var found, marked int
	var pending bool
	err := s.Pool.QueryRow(ctx, `
		WITH j AS (SELECT id, state = 'pending' AS pending, (kill_claim_id IS NOT DISTINCT FROM $7::uuid OR `+leaseRanOutSQL+`) AS owned FROM deprovision_jobs
		            WHERE identity_id = $1 AND kind = $2 AND step = $3 AND target = $4 AND ($6::uuid IS NULL OR id = $6) FOR UPDATE),
		     u AS (UPDATE deprovision_jobs d SET attempts = attempts + 1, last_error = $5, updated_at = now()
		            FROM j WHERE d.id = j.id AND ($6::uuid IS NULL OR (j.pending AND j.owned)) RETURNING 1)
		SELECT (SELECT count(*) FROM j), (SELECT count(*) FROM u), COALESCE((SELECT bool_or(pending) FROM j), false)`,
		identityID, kind, k.Step, k.Target, msg, k.occurrence(), k.claim()).Scan(&found, &marked, &pending)
	if err != nil {
		return fmt.Errorf("store: fail deprovision job: %w", err)
	}
	switch {
	case k.ID != uuid.Nil && found == 0:
		return ErrSuperseded
	case k.ID != uuid.Nil && found > 0 && marked == 0 && pending:
		return ErrKillHeld // another attempt's claim owns the row
	}
	return nil
}

// ReopenDeprovisionJob makes a finished step pending again: a run the ledger counted done that is
// found live once more.
func (s PG) ReopenDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k JobKey) error {
	if _, err := s.Pool.Exec(ctx, `
		UPDATE deprovision_jobs SET state = 'pending', audit_event_id = NULL, audit_event_at = NULL, audit_event_payload = NULL, kill_claimed_at = NULL, kill_claim_id = NULL, kill_from = NULL, updated_at = now()
		 WHERE identity_id = $1 AND kind = $2 AND step = $3 AND target = $4`, identityID, kind, k.Step, k.Target); err != nil {
		return fmt.Errorf("store: reopen deprovision job: %w", err)
	}
	return nil
}

// PinDeprovisionEvent — see LeaverStore. A reopened row is a new occurrence and holds no pin. With k.ID set, the pin
// is made on that row only: a row a later suspension replaced is ErrSuperseded and nothing is pinned.
func (s PG) PinDeprovisionEvent(ctx context.Context, identityID uuid.UUID, kind string, k JobKey, id uuid.UUID, at time.Time) (uuid.UUID, time.Time, error) {
	var gotID uuid.UUID
	var gotAt time.Time
	err := s.Pool.QueryRow(ctx, `
		UPDATE deprovision_jobs SET audit_event_id = COALESCE(audit_event_id, $5), audit_event_at = COALESCE(audit_event_at, $6)
		 WHERE identity_id = $1 AND kind = $2 AND step = $3 AND target = $4 AND ($7::uuid IS NULL OR id = $7)
		RETURNING audit_event_id, audit_event_at`, identityID, kind, k.Step, k.Target, id, at, k.occurrence()).Scan(&gotID, &gotAt)
	if errors.Is(err, pgx.ErrNoRows) && k.ID != uuid.Nil {
		return uuid.Nil, time.Time{}, ErrSuperseded
	}
	if err != nil {
		return uuid.Nil, time.Time{}, fmt.Errorf("store: pin deprovision event: %w", err)
	}
	return gotID, gotAt, nil
}
