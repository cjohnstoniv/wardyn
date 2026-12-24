// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrServiceNameTaken is CreateServiceIdentity's refusal of a name a principal-keyed table already holds
// (or a service identity already carries), so no new identity inherits another's grants or history.
var ErrServiceNameTaken = errors.New("store: that service identity name is already in use")

// ErrServiceSponsorInvalid is the refusal of a sponsor that is not exactly the principal of a bound,
// non-deactivated identity.
var ErrServiceSponsorInvalid = errors.New("store: the sponsor is not a bound, active identity")

// ErrServiceSponsorsChanged is the refusal of a sponsor_cap turn-on whose validated co-sponsors are not the identity's
// co-sponsors now.
var ErrServiceSponsorsChanged = errors.New("store: the co-sponsors changed since sponsor_cap was checked")

// ErrServiceUserTypeUnknown is CreateServiceIdentity's refusal for a user type with no user_types row.
var ErrServiceUserTypeUnknown = errors.New("store: no such user type")

// ErrServiceTokenCap is CreateServiceToken's refusal when the identity already holds the most live tokens.
var ErrServiceTokenCap = errors.New("store: the service identity holds the maximum number of live tokens")

// ErrServiceIdentityInactive is the refusal of a write to a service identity that is retired, or, for a
// token mint, suspended or sponsored by someone else than the minter.
var ErrServiceIdentityInactive = errors.New("store: the service identity is not active")

// ErrServiceIdentityControlTarget is the refusal of a change an identity controller makes to an identity controller.
var ErrServiceIdentityControlTarget = errors.New("store: an identity controller cannot be the target of an identity control change")

// ErrServiceSuspensionNotOwn is the refusal of a resume, by an identity controller, of a suspension someone else made.
var ErrServiceSuspensionNotOwn = errors.New("store: the suspension was not made by this identity controller")

type actingControllerKey struct{}

type actingController struct {
	name  string
	since time.Time
}

// WithActingController marks ctx as the request of the identity controller name, admitted while its sponsor_since
// was since. UpdateServiceIdentityQ and RetireServiceIdentity then read that controller's row FOR SHARE, before the
// target's row is locked, and refuse with ErrIdentityDeactivated once the controller is suspended, retired, no longer
// a controller or re-sponsored. A suspension of the controller takes its row FOR UPDATE, so the write either commits
// before it or is refused.
func WithActingController(ctx context.Context, name string, since time.Time) context.Context {
	return context.WithValue(ctx, actingControllerKey{}, actingController{name: name, since: since})
}

func actingControllerFrom(ctx context.Context) (actingController, bool) {
	c, ok := ctx.Value(actingControllerKey{}).(actingController)
	return c, ok && c.name != ""
}

type actingControllerSponsorshipKey struct{}

type actingControllerSponsorship struct {
	sponsor string
	since   time.Time
}

// WithActingControllerSponsorship records that the acting identity controller (WithActingController) was admitted
// by a request of sponsor, who held a sponsorship of it since since. checkActingController then also refuses once
// sponsor no longer holds that sponsorship of the controller.
func WithActingControllerSponsorship(ctx context.Context, sponsor string, since time.Time) context.Context {
	return context.WithValue(ctx, actingControllerSponsorshipKey{}, actingControllerSponsorship{sponsor: sponsor, since: since})
}

// checkActingController locks the identity controller name FOR SHARE in q's transaction and refuses with
// ErrIdentityDeactivated unless it is usable, a controller and still on the sponsorship it was admitted under. When
// ctx records the sponsorship of the person that admitted it, that person must still hold it, read after the lock.
func checkActingController(ctx context.Context, q Querier, name string, since time.Time) error {
	var usable bool
	var sponsorSince time.Time
	err := q.QueryRow(ctx, `SELECT suspended_at IS NULL AND retired_at IS NULL AND controller, sponsor_since
		FROM service_identities WHERE name = $1 FOR SHARE`, name).Scan(&usable, &sponsorSince)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrIdentityDeactivated
	case err != nil:
		return fmt.Errorf("store: check identity controller: %w", err)
	case !usable || !sponsorSince.Equal(since):
		return ErrIdentityDeactivated
	}
	if sp, ok := ctx.Value(actingControllerSponsorshipKey{}).(actingControllerSponsorship); ok && sp.sponsor != "" {
		held, err := holdsServiceSponsorshipQ(ctx, q, name, sp.sponsor, sp.since)
		if err != nil {
			return err
		}
		if !held {
			return ErrIdentityDeactivated
		}
	}
	return nil
}

// checkActingControllerOf is checkActingController for the identity controller ctx carries, and nil when it carries none.
func checkActingControllerOf(ctx context.Context, q Querier) error {
	c, ok := actingControllerFrom(ctx)
	if !ok {
		return nil
	}
	return checkActingController(ctx, q, c.name, c.since)
}

// lockServiceIdentityForChange locks name for ch. The acting identity controller is read first, so a suspension of
// the controller either waits for this write or refuses it, and the controller refusals come before any write.
func lockServiceIdentityForChange(ctx context.Context, tx Querier, name string, ch ServiceIdentityChange) (types.ServiceIdentity, error) {
	if err := checkActingControllerOf(ctx, tx); err != nil {
		return types.ServiceIdentity{}, err
	}
	before, err := lockServiceIdentity(ctx, tx, name)
	if err != nil {
		return types.ServiceIdentity{}, err
	}
	switch {
	case ch.TargetNotController && before.Controller:
		return types.ServiceIdentity{}, ErrServiceIdentityControlTarget
	case ch.Suspended != nil && !*ch.Suspended && before.SuspendedAt != nil &&
		ch.ResumeOnlyIfSuspendedBy != "" && before.SuspendedBy != ch.ResumeOnlyIfSuspendedBy:
		return types.ServiceIdentity{}, ErrServiceSuspensionNotOwn
	}
	return before, nil
}

// takesOverSuspension reports whether ch suspends an identity again that an identity controller suspended, by a caller
// that is not a service: the suspension then becomes the caller's.
func takesOverSuspension(before types.ServiceIdentity, ch ServiceIdentityChange) bool {
	return ch.Suspended != nil && *ch.Suspended && before.SuspendedAt != nil &&
		strings.HasPrefix(before.SuspendedBy, types.ServicePrincipalPrefix) && !strings.HasPrefix(ch.By, types.ServicePrincipalPrefix)
}

// ServiceIdentityStore holds service identities (migration 0157, #1508). Optional, like PersonStore: the
// API answers 501 on a store without it.
type ServiceIdentityStore interface {
	// CreateServiceIdentity inserts si, or refuses with ErrServiceNameTaken or ErrServiceSponsorInvalid.
	CreateServiceIdentity(ctx context.Context, si types.ServiceIdentity) (types.ServiceIdentity, error)
	// GetServiceIdentity is the row named name, or ErrNotFound.
	GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error)
	// ListServiceIdentities returns identities by name, narrowed to those sponsor sponsors or co-sponsors when it is not
	// empty, with each one's co-sponsors.
	ListServiceIdentities(ctx context.Context, sponsor string, p Page) ([]types.ServiceIdentity, error)
	// UpdateServiceIdentity applies ch to a non-retired identity. A sponsor change sets sponsor_since and
	// revokes every live token of the identity in the same transaction. ErrNotFound, ErrServiceIdentityInactive
	// (retired) and ErrServiceSponsorInvalid are the refusals.
	UpdateServiceIdentity(ctx context.Context, name string, ch ServiceIdentityChange) (ServiceIdentityChanged, error)
	// RetireServiceIdentity retires a non-retired identity and revokes its live tokens in one transaction.
	RetireServiceIdentity(ctx context.Context, name, by string) (ServiceIdentityChanged, error)
	// CreateServiceToken inserts t, a token of service:<name>, only while the identity is active, its
	// sponsor still sponsors it and it holds fewer than maxLive live tokens, counted in the same
	// transaction under a row lock that serialises concurrent mints: ErrNotFound for no such identity,
	// ErrServiceIdentityInactive, or ErrServiceTokenCap.
	CreateServiceToken(ctx context.Context, name, sponsor string, maxLive int, t types.APIToken, raw string) (types.APIToken, error)
	// ServiceStillSponsored reports whether name is usable, still sponsored by sponsor, and not re-sponsored
	// since openedAt, an application-clock instant that is translated to the database clock sponsor_since
	// is written on.
	ServiceStillSponsored(ctx context.Context, name, sponsor string, openedAt time.Time) (bool, error)
	// ServiceSponsorStanding reports whether name is usable, was not re-sponsored after asOf, and sponsor is a current
	// sponsor of it. anchored asks for authority that belongs to one token, so the sponsor must also have held the
	// sponsorship since asOf; not anchored asks for the identity's own authority (a run, a binding, a workload), so a
	// current sponsor counts whenever they became one. asOf is an application-clock instant, translated as in
	// ServiceStillSponsored.
	ServiceSponsorStanding(ctx context.Context, name, sponsor string, asOf time.Time, anchored bool) (bool, error)
}

var _ ServiceIdentityStore = PG{}

// ServiceIdentityChange is a PATCH: the fields that are not nil change.
type ServiceIdentityChange struct {
	Description *string
	Sponsor     *string
	Suspended   *bool
	SponsorCap  *bool
	// PrewrappedPrefix sets (or, "", removes) the prefix the identity may register prewrapped images under.
	PrewrappedPrefix *string
	By               string
	// TargetNotController refuses the change with ErrServiceIdentityControlTarget when the identity is an identity
	// controller.
	TargetNotController bool
	// CoSponsorsChecked, when set, is the co-sponsor set a sponsor_cap turn-on validated. The change is refused with
	// ErrServiceSponsorsChanged when the locked identity's co-sponsors are a different set.
	CoSponsorsChecked *[]string
	// ResumeOnlyIfSuspendedBy, when set, refuses a resume of an identity whose suspension was made by anyone
	// else, with ErrServiceSuspensionNotOwn. A resume of an identity that is not suspended is not refused.
	ResumeOnlyIfSuspendedBy string
}

// ServiceIdentityChanged is what a committed change did.
type ServiceIdentityChanged struct {
	Before, After types.ServiceIdentity
	TokensRevoked int
	// TrustsRemoved counts the inbound trusts a sponsor change or a retire deleted with the tokens.
	TrustsRemoved int
	// ChecksEnded counts the running prewrapped image checks of rows the identity registered that the change ended.
	ChecksEnded int
	// RunsToEnd, for a change that suspends the identity (or suspends it again) or moves its sponsor, is its runs live
	// or owed a teardown in the change's transaction: the runs that change ends, read before a later resume, or the
	// incoming sponsor, can admit another.
	RunsToEnd []uuid.UUID
}

// serviceIdentityCols is the column list every read of a service identity uses. The prefix reads as ” unless it
// was granted under the current sponsor_since: a sponsor change by any writer, an older server's included, ends it.
const serviceIdentityCols = `name, description, sponsor, sponsor_since, user_type, sponsor_cap, created_by, created_at,
	suspended_at, COALESCE(suspended_by, ''), retired_at, COALESCE(retired_by, ''),
	CASE WHEN prewrapped_prefix_since = sponsor_since THEN prewrapped_prefix ELSE '' END, controller, primary_since`

// serviceIdentityDests are the scan targets of si, in serviceIdentityCols' order.
func serviceIdentityDests(si *types.ServiceIdentity) []any {
	return []any{&si.Name, &si.Description, &si.Sponsor, &si.SponsorSince, &si.UserType, &si.SponsorCap, &si.CreatedBy, &si.CreatedAt,
		&si.SuspendedAt, &si.SuspendedBy, &si.RetiredAt, &si.RetiredBy, &si.PrewrappedPrefix, &si.Controller, &si.PrimarySince}
}

func scanServiceIdentity(row pgx.Row) (types.ServiceIdentity, error) {
	var si types.ServiceIdentity
	err := row.Scan(serviceIdentityDests(&si)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.ServiceIdentity{}, ErrNotFound
	}
	if err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: scan service identity: %w", err)
	}
	si.State = si.BaseState()
	return si, nil
}

// servicePrincipalProbes are the principal-keyed columns a new service name must not appear in, the list
// migration 0157 refuses an upgrade over. A grant or secret written early would otherwise be inherited.
var servicePrincipalProbes = [][3]string{
	{"principal_identities", "principal", "true"},
	{"people", "principal", "true"},
	{"api_tokens", "principal", "true"},
	{"ssh_public_keys", "principal", "true"},
	{"agent_runs", "created_by", "true"},
	{"workspaces", "owned_by", "true"},
	{"secrets", "owned_by", "true"},
	{"capability_grants", "subject", "subject_type = 'user'"},
	{"governance_memberships", "subject", "subject_type = 'user'"},
}

// sponsorBound locks the sponsor's identity row FOR SHARE, so the unbind that would release it waits for
// this transaction, and reports whether a bound, non-deactivated, non-purged identity holds it exactly.
func sponsorBound(ctx context.Context, tx Querier, sponsor string) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM principal_identities
		WHERE principal = $1 AND deactivated_at IS NULL AND purged_at IS NULL LIMIT 1 FOR SHARE`, sponsor).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check sponsor: %w", err)
	}
	return true, nil
}

func (s PG) CreateServiceIdentity(ctx context.Context, si types.ServiceIdentity) (types.ServiceIdentity, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: create service identity: %w", err)
	}
	defer db.Rollback(ctx, tx)
	out, err := CreateServiceIdentityQ(ctx, tx, si)
	if err != nil {
		return types.ServiceIdentity{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: commit service identity: %w", err)
	}
	return out, nil
}

// CreateServiceIdentityQ is CreateServiceIdentity's statements on tx (a pgx.Tx), which a held governance
// change applies inside the decision transaction.
func CreateServiceIdentityQ(ctx context.Context, tx Querier, si types.ServiceIdentity) (types.ServiceIdentity, error) {
	if err := ruleDelegatePersonSubject(ctx, tx, "service_identities.sponsor", si.Sponsor); err != nil {
		return types.ServiceIdentity{}, err
	}
	principal := si.Principal()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('service_identities:' || $1, 0))`, si.Name); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: create service identity: %w", err)
	}
	for _, p := range servicePrincipalProbes {
		var held bool
		q := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE lower(%s) = $1 AND %s)`, p[0], p[1], p[2])
		if err := tx.QueryRow(ctx, q, principal).Scan(&held); err != nil {
			return types.ServiceIdentity{}, fmt.Errorf("store: probe %s: %w", p[0], err)
		}
		if held {
			return types.ServiceIdentity{}, ErrServiceNameTaken
		}
	}
	// Checked before the INSERT so a taken name is a plain refusal, not a failed statement that would end tx.
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_identities WHERE name = $1)`, si.Name).Scan(&taken); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: create service identity: %w", err)
	}
	if taken {
		return types.ServiceIdentity{}, ErrServiceNameTaken
	}
	if ok, err := sponsorBound(ctx, tx, si.Sponsor); err != nil {
		return types.ServiceIdentity{}, err
	} else if !ok {
		return types.ServiceIdentity{}, ErrServiceSponsorInvalid
	}
	// user_type has no foreign key: the lock orders this create against DeleteUserType, and the type is
	// read after it.
	var typeKnown bool
	if _, err := tx.Exec(ctx, userTypeWriteLock, si.UserType); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: create service identity: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_types WHERE id = $1)`, si.UserType).Scan(&typeKnown); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: create service identity: %w", err)
	}
	if !typeKnown {
		return types.ServiceIdentity{}, ErrServiceUserTypeUnknown
	}
	out, err := scanServiceIdentity(tx.QueryRow(ctx, `
		INSERT INTO service_identities (name, description, sponsor, sponsor_since, user_type, created_by, created_at, sponsor_cap, controller)
		SELECT $1, $2, $3, c.at, $4, $5, c.at, $6, $7 FROM (SELECT clock_timestamp() AS at) c RETURNING `+serviceIdentityCols,
		si.Name, si.Description, si.Sponsor, si.UserType, si.CreatedBy, si.SponsorCap, si.Controller))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return types.ServiceIdentity{}, ErrServiceNameTaken
	}
	if err != nil {
		return types.ServiceIdentity{}, err
	}
	return out, nil
}

// GetServiceIdentityForUpdateQ reads name FOR UPDATE on tx (a pgx.Tx), retired or not; ErrNotFound when
// missing.
func GetServiceIdentityForUpdateQ(ctx context.Context, tx Querier, name string) (types.ServiceIdentity, error) {
	return scanServiceIdentity(tx.QueryRow(ctx, `SELECT `+serviceIdentityCols+` FROM service_identities WHERE name = $1 FOR UPDATE`, name))
}

func (s PG) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	return getServiceIdentityQ(ctx, s.Pool, name)
}

func (s PG) ListServiceIdentities(ctx context.Context, sponsor string, p Page) ([]types.ServiceIdentity, error) {
	q, args := p.appendTo(`SELECT `+serviceIdentityCols+`, `+coSponsorsCol+` FROM service_identities si WHERE ($1 = '' OR si.sponsor = $1 OR `+db.ServiceCoSponsorSQL("$1")+`) ORDER BY si.name`, []any{sponsor})
	return collect(ctx, s.Pool, "list", "service identities", q, args, scanServiceIdentityWithCoSponsors)
}

// lockServiceIdentity reads name FOR UPDATE inside tx: ErrNotFound, or ErrServiceIdentityInactive when retired.
func lockServiceIdentity(ctx context.Context, tx Querier, name string) (types.ServiceIdentity, error) {
	si, err := scanServiceIdentity(tx.QueryRow(ctx, `SELECT `+serviceIdentityCols+` FROM service_identities WHERE name = $1 FOR UPDATE`, name))
	if err != nil {
		return types.ServiceIdentity{}, err
	}
	if si.RetiredAt != nil {
		return si, ErrServiceIdentityInactive
	}
	return si, nil
}

// LockServiceIdentityQ takes name's row lock on q, a transaction, ahead of a lock that must come after it. Its errors
// are lockServiceIdentity's.
func LockServiceIdentityQ(ctx context.Context, q Querier, name string) error {
	_, err := lockServiceIdentity(ctx, q, name)
	return err
}

// revokeServiceTokens revokes every live token of service:<name>, returning how many. Every stamp here
// is on the database clock, the clock a token's created_at is translated onto.
func revokeServiceTokens(ctx context.Context, tx Querier, name string) (int, error) {
	tag, err := tx.Exec(ctx, `UPDATE api_tokens SET revoked_at = clock_timestamp() WHERE principal = $1 AND revoked_at IS NULL`,
		types.ServicePrincipalPrefix+name)
	if err != nil {
		return 0, fmt.Errorf("store: revoke service tokens: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// endServicePrewrappedChecks sets the deadline of every running check of a row service:<name> registered to now. Its
// verdict is then never published (FinishImageCheck and FinishServiceImageCheck refuse a late one), its row reads as
// interrupted, and the check's own worker stops at its next liveness test. A prefix change, a new sponsor, a suspension
// and a retirement run it.
func endServicePrewrappedChecks(ctx context.Context, tx Querier, name string) (int, error) {
	tag, err := tx.Exec(ctx, `UPDATE base_images SET check_deadline = clock_timestamp()
		WHERE registered_by = $1 AND check_status = 'checking' AND check_deadline > clock_timestamp()`,
		types.ServicePrincipalPrefix+name)
	if err != nil {
		return 0, fmt.Errorf("store: end the service identity's image checks: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (s PG) UpdateServiceIdentity(ctx context.Context, name string, ch ServiceIdentityChange) (ServiceIdentityChanged, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: update service identity: %w", err)
	}
	defer db.Rollback(ctx, tx)
	out, err := UpdateServiceIdentityQ(ctx, tx, name, ch)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: commit service identity update: %w", err)
	}
	return out, nil
}

// updateServicePrewrappedPrefix writes the identity's prewrapped prefix for ch and ends the running checks that a
// prefix change, a sponsor move or a suspension makes unwelcome, returning how many it ended. It runs after the
// sponsor-move write, so sponsor_since is already the new one.
func updateServicePrewrappedPrefix(ctx context.Context, tx Querier, name string, before types.ServiceIdentity, ch ServiceIdentityChange, moving bool) (int, error) {
	// The prefix is bound to the sponsorship it is granted under (prewrapped_prefix_since = sponsor_since, the read
	// rule in serviceIdentityCols). A new sponsor starts with none unless this same change names one, which is then
	// bound to the new sponsor_since. A sponsor move always rewrites both columns, so no stale value is left behind.
	prefixTo := before.PrewrappedPrefix
	switch {
	case ch.PrewrappedPrefix != nil:
		prefixTo = *ch.PrewrappedPrefix
	case moving:
		prefixTo = ""
	}
	if prefixTo != before.PrewrappedPrefix || moving {
		if _, err := tx.Exec(ctx, `UPDATE service_identities SET prewrapped_prefix = $2,
			prewrapped_prefix_since = CASE WHEN $2 = '' THEN NULL ELSE sponsor_since END WHERE name = $1`, name, prefixTo); err != nil {
			return 0, fmt.Errorf("store: update service identity: %w", err)
		}
	}
	suspending := ch.Suspended != nil && *ch.Suspended && before.SuspendedAt == nil
	if prefixTo != before.PrewrappedPrefix || moving || suspending {
		return endServicePrewrappedChecks(ctx, tx, name)
	}
	return 0, nil
}

// writeSuspension applies the suspend, resume or take-over ch asks of the identity before, in tx.
func writeSuspension(ctx context.Context, tx Querier, name string, before types.ServiceIdentity, ch ServiceIdentityChange) error {
	var err error
	switch {
	case ch.Suspended != nil && *ch.Suspended && before.SuspendedAt == nil:
		_, err = tx.Exec(ctx, `UPDATE service_identities SET suspended_at = clock_timestamp(), suspended_by = $2 WHERE name = $1`, name, ch.By)
	case ch.Suspended != nil && !*ch.Suspended && before.SuspendedAt != nil:
		_, err = tx.Exec(ctx, `UPDATE service_identities SET suspended_at = NULL, suspended_by = NULL WHERE name = $1`, name)
	case takesOverSuspension(before, ch):
		// A person's suspension of an identity an identity controller suspended takes the suspension over, so the
		// controller cannot resume it. The suspension time is kept.
		_, err = tx.Exec(ctx, `UPDATE service_identities SET suspended_by = $2 WHERE name = $1`, name, ch.By)
	}
	if err != nil {
		return fmt.Errorf("store: update service identity: %w", err)
	}
	return nil
}

// sameCoSponsors reports whether names are exactly the people of cos, in any order.
func sameCoSponsors(names []string, cos []types.ServiceSponsorship) bool {
	have := make([]string, 0, len(cos))
	for _, c := range cos {
		have = append(have, c.Sponsor)
	}
	return len(names) == len(have) && slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(have)))
}

// UpdateServiceIdentityQ is UpdateServiceIdentity's statements on tx (a pgx.Tx), which a held governance
// change applies inside the decision transaction. A sponsor change also deletes the previous sponsor's outstanding
// attach tickets on the identity's runs.
func UpdateServiceIdentityQ(ctx context.Context, tx Querier, name string, ch ServiceIdentityChange) (ServiceIdentityChanged, error) {
	if ch.Sponsor != nil {
		if err := ruleDelegatePersonSubject(ctx, tx, "service_identities.sponsor", *ch.Sponsor); err != nil {
			return ServiceIdentityChanged{}, err
		}
	}
	if _, err := lockServiceIdentityForChange(ctx, tx, name, ch); err != nil {
		return ServiceIdentityChanged{}, err
	}
	// Read after the lock, with the co-sponsors, as a statement of its own.
	before, err := getServiceIdentityQ(ctx, tx, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	out := ServiceIdentityChanged{Before: before}
	// Every refusal comes before the first write, so a refused change has written nothing in tx.
	moving := ch.Sponsor != nil && *ch.Sponsor != before.Sponsor
	if turningCapOn := ch.SponsorCap != nil && *ch.SponsorCap && !before.SponsorCap; turningCapOn && ch.CoSponsorsChecked != nil && !moving &&
		!sameCoSponsors(*ch.CoSponsorsChecked, before.CoSponsors) {
		return ServiceIdentityChanged{}, ErrServiceSponsorsChanged
	}
	if moving {
		if ok, err := sponsorBound(ctx, tx, *ch.Sponsor); err != nil {
			return ServiceIdentityChanged{}, err
		} else if !ok {
			return ServiceIdentityChanged{}, ErrServiceSponsorInvalid
		}
	}
	if ch.Description != nil {
		if _, err = tx.Exec(ctx, `UPDATE service_identities SET description = $2 WHERE name = $1`, name, *ch.Description); err != nil {
			return ServiceIdentityChanged{}, fmt.Errorf("store: update service identity: %w", err)
		}
	}
	if moving {
		// The cutoff is set in the same transaction as the revoke, so a mint whose row commits after the
		// revoke's snapshot still carries a created_at at or before it and never authenticates.
		if _, err = tx.Exec(ctx, `UPDATE service_identities SET sponsor = $2, sponsor_since = clock_timestamp(), primary_since = NULL WHERE name = $1`, name, *ch.Sponsor); err != nil {
			return ServiceIdentityChanged{}, fmt.Errorf("store: update service identity: %w", err)
		}
		// A new sponsor starts with no co-sponsors. Each row also stops counting by itself, because it was granted
		// under the old sponsor_since; the delete keeps the table from filling with them.
		if _, err = tx.Exec(ctx, `DELETE FROM service_identity_sponsors WHERE service_name = $1`, name); err != nil {
			return ServiceIdentityChanged{}, fmt.Errorf("store: end the co-sponsors: %w", err)
		}
		// A trust names the identity, not its sponsor: a new sponsor starts with none, as with tokens. Trusts go
		// before tokens, the lock order of InboundTrustStore, so an admin's trust delete cannot deadlock this.
		if out.TrustsRemoved, err = removeInboundTrustsOf(ctx, tx, name); err != nil {
			return ServiceIdentityChanged{}, err
		}
		if out.TokensRevoked, err = revokeServiceTokens(ctx, tx, name); err != nil {
			return ServiceIdentityChanged{}, err
		}
		// The previous sponsor's tickets on this identity's runs end with the sponsorship they were minted under,
		// whatever the two clocks say (a support ticket's authority is its grant, so it is kept). A sponsor's mint
		// holds this row FOR SHARE (MintAttachTicket), so none lands after this delete under the old sponsor.
		if _, err = endSponsorAttachTickets(ctx, tx, name, before.Sponsor); err != nil {
			return ServiceIdentityChanged{}, err
		}
	}
	if out.ChecksEnded, err = updateServicePrewrappedPrefix(ctx, tx, name, before, ch, moving); err != nil {
		return ServiceIdentityChanged{}, err
	}
	if ch.SponsorCap != nil && *ch.SponsorCap != before.SponsorCap {
		if _, err = tx.Exec(ctx, `UPDATE service_identities SET sponsor_cap = $2 WHERE name = $1`, name, *ch.SponsorCap); err != nil {
			return ServiceIdentityChanged{}, fmt.Errorf("store: update service identity: %w", err)
		}
	}
	if err = writeSuspension(ctx, tx, name, before, ch); err != nil {
		return ServiceIdentityChanged{}, err
	}
	if out.RunsToEnd, err = serviceRunsToEndQ(ctx, tx, name, ch, moving); err != nil {
		return ServiceIdentityChanged{}, err
	}
	if out.After, err = getServiceIdentityQ(ctx, tx, name); err != nil {
		return ServiceIdentityChanged{}, err
	}
	return out, nil
}

// serviceRunsToEndQ is the ids of the runs of service:<name> that are live or owed a teardown, as ListRunsToEndBy
// reads them, inside tx; nil for a change that neither suspends the identity (or suspends it again) nor moves its
// sponsor.
func serviceRunsToEndQ(ctx context.Context, tx Querier, name string, ch ServiceIdentityChange, moving bool) ([]uuid.UUID, error) {
	if (ch.Suspended == nil || !*ch.Suspended) && !moving {
		return nil, nil
	}
	var ids []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(id::text ORDER BY created_at, id), '{}') FROM agent_runs
		WHERE created_by = $1 AND (state = ANY($2) OR teardown_owed_at IS NOT NULL)`,
		types.ServicePrincipalPrefix+name, nonTerminalStateNames()).Scan(&ids); err != nil {
		return nil, fmt.Errorf("store: list the service identity's runs to end: %w", err)
	}
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return nil, fmt.Errorf("store: list the service identity's runs to end: %w", err)
		}
		out = append(out, u)
	}
	return out, nil
}

func (s PG) RetireServiceIdentity(ctx context.Context, name, by string) (ServiceIdentityChanged, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: retire service identity: %w", err)
	}
	defer db.Rollback(ctx, tx)
	if err := checkActingControllerOf(ctx, tx); err != nil {
		return ServiceIdentityChanged{}, err
	}
	if _, err := lockServiceIdentity(ctx, tx, name); err != nil {
		return ServiceIdentityChanged{}, err
	}
	// Read after the lock, with the co-sponsors, as a statement of its own.
	before, err := getServiceIdentityQ(ctx, tx, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	if _, err = tx.Exec(ctx, `
		UPDATE service_identities SET retired_at = clock_timestamp(), retired_by = $2,
			prewrapped_prefix = '', prewrapped_prefix_since = NULL WHERE name = $1`, name, by); err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: retire service identity: %w", err)
	}
	trusts, err := removeInboundTrustsOf(ctx, tx, name) // before the tokens: InboundTrustStore's lock order
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	revoked, err := revokeServiceTokens(ctx, tx, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	// Its namespace bindings go with it: a retired identity is never a workload's authority again.
	if _, err = tx.Exec(ctx, `DELETE FROM workload_bindings WHERE service = $1`, name); err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: delete retired service identity's workload bindings: %w", err)
	}
	checks, err := endServicePrewrappedChecks(ctx, tx, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	after, err := getServiceIdentityQ(ctx, tx, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: commit service identity retire: %w", err)
	}
	return ServiceIdentityChanged{Before: before, After: after, TokensRevoked: revoked, TrustsRemoved: trusts, ChecksEnded: checks}, nil
}

func (s PG) CreateServiceToken(ctx context.Context, name, sponsor string, maxLive int, t types.APIToken, raw string) (types.APIToken, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.APIToken{}, fmt.Errorf("store: create service token: %w", err)
	}
	defer db.Rollback(ctx, tx)
	// FOR UPDATE: two mints, and a sponsor change or retire, queue on the row. A change waits for the
	// insert and then revokes the token; a mint after a change re-reads the new sponsor and refuses; and
	// the live count below is exact for the mint that holds the lock.
	si, err := scanServiceIdentity(tx.QueryRow(ctx, `SELECT `+serviceIdentityCols+` FROM service_identities WHERE name = $1 FOR UPDATE`, name))
	if err != nil {
		return types.APIToken{}, err
	}
	if !si.Usable() {
		return types.APIToken{}, ErrServiceIdentityInactive
	}
	// Read after the lock, as its own statement, so a removal that committed while this mint waited is seen.
	since, held, err := serviceSponsorshipSinceQ(ctx, tx, name, sponsor)
	if err != nil {
		return types.APIToken{}, err
	}
	if !held {
		return types.APIToken{}, ErrServiceIdentityInactive
	}
	t.Sponsor, t.SponsorSince = sponsor, &since
	var live int
	// Exchanged tokens are capped per trust (CreateExchangedToken), never against the sponsor's own mints.
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE principal = $1 AND `+apiTokenLive+
		` AND NOT EXISTS (SELECT 1 FROM inbound_trust_tokens l WHERE l.token_id = api_tokens.id)`,
		types.ServicePrincipalPrefix+name).Scan(&live); err != nil {
		return types.APIToken{}, fmt.Errorf("store: count service tokens: %w", err)
	}
	if live >= maxLive {
		return types.APIToken{}, ErrServiceTokenCap
	}
	out, err := s.insertAPIToken(ctx, tx, t, raw)
	if err != nil {
		return types.APIToken{}, err
	}
	// A token at or before sponsor_since never authenticates (verifyServiceToken): refuse it rather than
	// hand back a credential that is dead on arrival.
	if !out.CreatedAt.After(si.SponsorSince) || !out.CreatedAt.After(since) {
		return types.APIToken{}, ErrServiceIdentityInactive
	}
	if err = tx.Commit(ctx); err != nil {
		return types.APIToken{}, fmt.Errorf("store: commit service token: %w", err)
	}
	return out, nil
}

func (s PG) ServiceStillSponsored(ctx context.Context, name, sponsor string, openedAt time.Time) (bool, error) {
	return s.ServiceSponsorStanding(ctx, name, sponsor, openedAt, true)
}

func (s PG) ServiceSponsorStanding(ctx context.Context, name, sponsor string, asOf time.Time, anchored bool) (bool, error) {
	anchor, err := db.CaptureAppClock(ctx, s.Pool, s.now)
	if err != nil {
		return false, err
	}
	si, err := s.GetServiceIdentity(ctx, name)
	if err != nil {
		return false, err
	}
	at := anchor.Translate(asOf)
	since, held := si.SponsorshipOf(sponsor)
	if !si.Usable() || !held || si.SponsorSince.After(at) {
		return false, nil
	}
	return !anchored || !since.After(at), nil
}

// EraseServiceIdentityAttributionOf clears person as the creator, suspender and retirer of every service
// identity, as the linker of every token move, and as the person who set inbound federation or added a trust, and
// returns how many service identity rows that changed
// and, by name, the identities that are not retired and that person still sponsors or co-sponsors. A sponsor is never
// cleared: tokens and runs are checked against it, so such an identity is handed to another sponsor, has the person
// removed or is retired first. A retired identity keeps its last sponsor. The person's co-sponsor rows that no longer
// count are deleted. On every other identity (one the person no longer sponsors, or a retired one) a trust they last
// confirmed no longer names them, and the tokens made under their sponsorship are revoked and lose their sponsor. An
// identity they still sponsor keeps both: its trusts speak for whoever confirmed them, and a removal finds them by it.
func (s PG) EraseServiceIdentityAttributionOf(ctx context.Context, person string) (cleared int, sponsored []string, err error) {
	if person == "" {
		return 0, nil, errors.New("store: erase service identity attribution: a person is required")
	}
	err = s.inTx(ctx, func(q Querier) error {
		// The switch names who last set it. It is cleared first: the switch row comes before identity rows in
		// InboundTrustStore's lock order.
		if _, err := q.Exec(ctx, `UPDATE inbound_federation SET updated_by = '' WHERE id AND updated_by = $1`, person); err != nil {
			return err
		}
		tag, err := q.Exec(ctx, `UPDATE service_identities
			SET created_by = CASE WHEN created_by = $1 THEN '' ELSE created_by END,
			    suspended_by = CASE WHEN suspended_by = $1 THEN '' ELSE suspended_by END,
			    retired_by = CASE WHEN retired_by = $1 THEN '' ELSE retired_by END
			WHERE created_by = $1 OR suspended_by = $1 OR retired_by = $1`, person)
		if err != nil {
			return err
		}
		cleared = int(tag.RowsAffected())
		// A token move names the person who linked it; clear that too. It is not counted in cleared.
		if _, err = q.Exec(ctx, `UPDATE api_token_moves SET linked_by = '' WHERE linked_by = $1`, person); err != nil {
			return err
		}
		// A trust names who added it and who last confirmed it. Its rows are locked in id order first, as every
		// trust writer takes them. created_by confers nothing; confirmed_by is the authority the trust exchanges for.
		if _, err := q.Exec(ctx, `SELECT id FROM inbound_trusts WHERE created_by = $1 OR confirmed_by = $1 ORDER BY id FOR UPDATE`, person); err != nil {
			return err
		}
		// The identities the person still sponsors, read after the trust locks as a separate statement. Nothing below
		// changes a trust's confirmer or a token's sponsor on one of them: who confirmed a trust is the authority it
		// speaks for, and a removal finds the person's trusts and tokens by those names.
		sponsored, err = collect(ctx, q, "list", "sponsored service identities",
			`SELECT si.name FROM service_identities si WHERE (si.sponsor = $1 OR `+db.ServiceCoSponsorSQL("$1")+`) AND si.retired_at IS NULL ORDER BY si.name`, []any{person},
			func(row pgx.Row) (string, error) {
				var name string
				err := row.Scan(&name)
				return name, err
			})
		if err != nil {
			return err
		}
		// Both lists are non-nil, so an empty one binds as an empty array, never as NULL (which would match nothing).
		keepNames := append([]string{}, sponsored...)
		keepPrincipals := make([]string, len(sponsored))
		for i, name := range sponsored {
			keepPrincipals[i] = types.ServicePrincipalPrefix + name
		}
		if _, err := q.Exec(ctx, `UPDATE inbound_trusts
			SET created_by = CASE WHEN created_by = $1 THEN '' ELSE created_by END,
			    confirmed_by = CASE WHEN confirmed_by = $1 AND service_name <> ALL($2) THEN '' ELSE confirmed_by END
			WHERE created_by = $1 OR (confirmed_by = $1 AND service_name <> ALL($2))`, person, keepNames); err != nil {
			return err
		}
		// A co-sponsor row naming the person that no longer counts (an earlier sponsorship's, or a retired identity's)
		// goes; a current one stays, and its identity is in the list returned, like the sponsor's own.
		if _, err := q.Exec(ctx, `DELETE FROM service_identity_sponsors cs USING service_identities si
			WHERE cs.service_name = si.name AND cs.sponsor = $1 AND (cs.granted_under <> si.sponsor_since OR si.retired_at IS NOT NULL)`, person); err != nil {
			return err
		}
		// A token the person's sponsorship minted, on an identity they no longer sponsor, no longer names them. It is
		// revoked in the same statement, so the cleared row never reads as a legacy token, which is the sponsor's.
		_, err = q.Exec(ctx, `UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, clock_timestamp()), sponsor = '', sponsor_since = NULL
			WHERE sponsor = $1 AND principal <> ALL($2)`, person, keepPrincipals)
		return err
	})
	if err != nil {
		return 0, nil, fmt.Errorf("store: erase service identity attribution: %w", err)
	}
	return cleared, sponsored, nil
}
