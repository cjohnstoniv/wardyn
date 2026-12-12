// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrServiceSponsorExists is the refusal of adding a person who already sponsors the identity.
var ErrServiceSponsorExists = errors.New("store: that person already sponsors the service identity")

// ErrServiceSponsorLimit is the refusal of adding a co-sponsor to an identity that already has the most.
var ErrServiceSponsorLimit = errors.New("store: the service identity already has the most co-sponsors")

// ErrServiceSponsorNotFound is the refusal of removing a person who does not sponsor the identity.
var ErrServiceSponsorNotFound = errors.New("store: that person does not sponsor the service identity")

// ErrServiceSponsorLast is the refusal of removing the sponsor when no co-sponsor is bound and active to take over.
var ErrServiceSponsorLast = errors.New("store: no co-sponsor can take over as the sponsor")

// ErrServiceSponsorPromotionChanged is the refusal of a removal that would now leave a different sponsor than the one
// an approver was shown.
var ErrServiceSponsorPromotionChanged = errors.New("store: the sponsor the removal would leave has changed")

// The co-sponsors of the identity aliased si, longest-standing first, as a JSON array: those of its current
// sponsorship only. It is read in exactly two statements, getServiceIdentityQ and ListServiceIdentities, neither of
// which locks a row, so its subquery sees a snapshot taken after any lock the transaction waited on.
const coSponsorsCol = `COALESCE((SELECT json_agg(json_build_object('sponsor', cs.sponsor, 'since', cs.since) ORDER BY cs.since, cs.sponsor)
	FROM service_identity_sponsors cs WHERE cs.service_name = si.name AND cs.granted_under = si.sponsor_since), '[]'::json)`

// scanServiceIdentityWithCoSponsors is scanServiceIdentity for a statement that selects the co-sponsor array after
// serviceIdentityCols.
func scanServiceIdentityWithCoSponsors(row pgx.Row) (types.ServiceIdentity, error) {
	var si types.ServiceIdentity
	var raw []byte
	err := row.Scan(append(serviceIdentityDests(&si), &raw)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.ServiceIdentity{}, ErrNotFound
	}
	if err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: scan service identity: %w", err)
	}
	if err := json.Unmarshal(raw, &si.CoSponsors); err != nil {
		return types.ServiceIdentity{}, fmt.Errorf("store: scan service identity co-sponsors: %w", err)
	}
	if len(si.CoSponsors) == 0 {
		si.CoSponsors = nil
	}
	si.State = si.BaseState()
	return si, nil
}

// getServiceIdentityQ reads name with its co-sponsors on q, taking no row lock, retired or not; ErrNotFound when
// missing. A write reads its After through it.
func getServiceIdentityQ(ctx context.Context, q Querier, name string) (types.ServiceIdentity, error) {
	return scanServiceIdentityWithCoSponsors(q.QueryRow(ctx, `SELECT `+serviceIdentityCols+`, `+coSponsorsCol+` FROM service_identities si WHERE si.name = $1`, name))
}

// serviceSponsorshipSinceQ is when person began holding a current sponsorship of name, and whether they hold one:
// the sponsor since the later of sponsor_since and primary_since, a co-sponsor since their row's since. A locked flow
// calls it after its lock, as a statement of its own.
func serviceSponsorshipSinceQ(ctx context.Context, q Querier, name, person string) (time.Time, bool, error) {
	var since *time.Time
	err := q.QueryRow(ctx, `SELECT CASE WHEN si.sponsor = $2 THEN GREATEST(si.sponsor_since, si.primary_since)
			ELSE (SELECT cs.since FROM service_identity_sponsors cs WHERE cs.service_name = si.name AND cs.sponsor = $2
			      AND cs.granted_under = si.sponsor_since) END
		FROM service_identities si WHERE si.name = $1`, name, person).Scan(&since)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: read service sponsorship: %w", err)
	}
	if since == nil {
		return time.Time{}, false, nil
	}
	return *since, true, nil
}

// holdsServiceSponsorshipQ reports whether person has held a current sponsorship of name, unbroken, since since. A
// zero since never holds one. A locked flow calls it after its lock, as a statement of its own.
func holdsServiceSponsorshipQ(ctx context.Context, q Querier, name, person string, since time.Time) (bool, error) {
	if person == "" || since.IsZero() {
		return false, nil
	}
	var held bool
	err := q.QueryRow(ctx, `SELECT `+db.ServiceSponsorshipSQL("$2::text", "$3::timestamptz")+` FROM service_identities si WHERE si.name = $1`,
		name, person, since).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check service sponsorship: %w", err)
	}
	return held, nil
}

// endSponsorAttachTickets deletes person's outstanding attach tickets on the runs of service identity name, and
// returns how many. A support ticket's authority is its grant, so it is kept.
func endSponsorAttachTickets(ctx context.Context, q Querier, name, person string) (int, error) {
	tag, err := q.Exec(ctx, `DELETE FROM attach_tickets t USING agent_runs r
		WHERE t.run_id = r.id AND r.created_by = $1 AND t.principal = $2 AND t.support_grant IS NULL`,
		types.ServicePrincipalPrefix+name, person)
	if err != nil {
		return 0, fmt.Errorf("store: end the previous sponsor's attach tickets: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// AddServiceIdentitySponsorQ makes sponsor a co-sponsor of the identity name on q, which is the direct write's
// transaction, a governance dry run's or the decision transaction of a held add. Every refusal comes before the first
// write: a held apply maps these errors to stale, and a stale decision commits its own state change, so an earlier
// write would commit with it.
func AddServiceIdentitySponsorQ(ctx context.Context, q Querier, name, sponsor string) (ServiceIdentityChanged, error) {
	if err := ruleDelegatePersonSubject(ctx, q, "service_identity_sponsors.sponsor", sponsor); err != nil {
		return ServiceIdentityChanged{}, err
	}
	si, err := lockServiceIdentity(ctx, q, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	if ok, err := sponsorBound(ctx, q, sponsor); err != nil {
		return ServiceIdentityChanged{}, err
	} else if !ok {
		return ServiceIdentityChanged{}, ErrServiceSponsorInvalid
	}
	if _, held, err := serviceSponsorshipSinceQ(ctx, q, name, sponsor); err != nil {
		return ServiceIdentityChanged{}, err
	} else if held || sponsor == si.Sponsor {
		return ServiceIdentityChanged{}, ErrServiceSponsorExists
	}
	before, err := getServiceIdentityQ(ctx, q, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	if len(before.CoSponsors) >= types.MaxServiceCoSponsors {
		return ServiceIdentityChanged{}, ErrServiceSponsorLimit
	}
	// Rows of an earlier sponsorship no longer count; the delete keeps them from piling up.
	if _, err := q.Exec(ctx, `DELETE FROM service_identity_sponsors WHERE service_name = $1 AND granted_under <> $2`, name, si.SponsorSince); err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: add service sponsor: %w", err)
	}
	tag, err := q.Exec(ctx, `INSERT INTO service_identity_sponsors (service_name, sponsor, since, granted_under)
		VALUES ($1, $2, clock_timestamp(), $3) ON CONFLICT DO NOTHING`, name, sponsor, si.SponsorSince)
	if err != nil {
		return ServiceIdentityChanged{}, fmt.Errorf("store: add service sponsor: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ServiceIdentityChanged{}, ErrServiceSponsorExists
	}
	after, err := getServiceIdentityQ(ctx, q, name)
	if err != nil {
		return ServiceIdentityChanged{}, err
	}
	return ServiceIdentityChanged{Before: before, After: after}, nil
}

// ServiceSponsorRemoval is what a removed sponsor cost the identity. TokensRevoked and TrustsRemoved are the embedded
// change's; Promoted is the co-sponsor who became the sponsor, when the sponsor was the one removed.
type ServiceSponsorRemoval struct {
	ServiceIdentityChanged
	// TicketsEnded counts the removed person's attach tickets on the identity's runs that the removal deleted.
	TicketsEnded int
	Promoted     string
}

// RemoveServiceIdentitySponsorQ removes sponsor, the identity's sponsor or one of its co-sponsors, from name on q.
// Removing the sponsor promotes the longest-standing co-sponsor who is bound and active, without moving
// sponsor_since, so everyone else's sponsorship survives. The removal revokes the tokens the removed person's
// sponsorship minted (and, on a promotion, every token an earlier release minted), deletes the trusts they last
// confirmed (on a promotion, every trust no remaining sponsor confirmed) and ends their attach tickets.
// reviewedSponsor is empty for a direct write and a dry run; a held apply passes the sponsor the approver saw the
// identity left with, and a different one is ErrServiceSponsorPromotionChanged. Every refusal comes before the
// first write (see AddServiceIdentitySponsorQ).
func RemoveServiceIdentitySponsorQ(ctx context.Context, q Querier, name, sponsor, reviewedSponsor string) (ServiceSponsorRemoval, error) {
	if _, err := lockServiceIdentity(ctx, q, name); err != nil {
		return ServiceSponsorRemoval{}, err
	}
	before, err := getServiceIdentityQ(ctx, q, name)
	if err != nil {
		return ServiceSponsorRemoval{}, err
	}
	var promote *types.ServiceSponsorship
	remaining := make([]string, 0, len(before.CoSponsors))
	leaves := before.Sponsor
	isCoSponsor := false
	for _, c := range before.CoSponsors {
		isCoSponsor = isCoSponsor || c.Sponsor == sponsor
	}
	switch {
	case sponsor == before.Sponsor:
		for i := range before.CoSponsors {
			ok, err := sponsorBound(ctx, q, before.CoSponsors[i].Sponsor)
			if err != nil {
				return ServiceSponsorRemoval{}, err
			}
			if ok {
				promote = &before.CoSponsors[i]
				break
			}
		}
		if promote == nil {
			return ServiceSponsorRemoval{}, ErrServiceSponsorLast
		}
		if err := ruleDelegatePersonSubject(ctx, q, "service_identities.sponsor", promote.Sponsor); err != nil {
			return ServiceSponsorRemoval{}, err
		}
		leaves = promote.Sponsor
	case isCoSponsor:
	default:
		return ServiceSponsorRemoval{}, ErrServiceSponsorNotFound
	}
	if reviewedSponsor != "" && leaves != reviewedSponsor {
		return ServiceSponsorRemoval{}, ErrServiceSponsorPromotionChanged
	}
	for _, c := range before.CoSponsors {
		if c.Sponsor != sponsor && (promote == nil || c.Sponsor != promote.Sponsor) {
			remaining = append(remaining, c.Sponsor)
		}
	}

	out := ServiceSponsorRemoval{ServiceIdentityChanged: ServiceIdentityChanged{Before: before}}
	if promote != nil {
		if _, err := q.Exec(ctx, `UPDATE service_identities SET sponsor = $2, primary_since = $3 WHERE name = $1`, name, promote.Sponsor, promote.Since); err != nil {
			return ServiceSponsorRemoval{}, fmt.Errorf("store: promote service sponsor: %w", err)
		}
		out.Promoted = promote.Sponsor
	}
	rowOf := sponsor
	if promote != nil {
		rowOf = promote.Sponsor
	}
	if _, err := q.Exec(ctx, `DELETE FROM service_identity_sponsors WHERE service_name = $1 AND sponsor = $2`, name, rowOf); err != nil {
		return ServiceSponsorRemoval{}, fmt.Errorf("store: remove service sponsor: %w", err)
	}

	// The trusts are locked before any token is revoked, the lock order of InboundTrustStore, so an admin's trust
	// delete cannot deadlock this. Their exchanged tokens are revoked here too, whatever sponsorship they record,
	// because the delete takes the links with it.
	trustQuery := `SELECT id FROM inbound_trusts WHERE service_name = $1 AND confirmed_by = $2 ORDER BY id FOR UPDATE`
	trustArgs := []any{name, sponsor}
	if promote != nil {
		trustQuery = `SELECT id FROM inbound_trusts WHERE service_name = $1 AND confirmed_by <> $2 AND NOT (confirmed_by = ANY($3::text[])) ORDER BY id FOR UPDATE`
		trustArgs = []any{name, promote.Sponsor, remaining}
	}
	trustIDs, err := collect(ctx, q, "lock", "inbound trusts", trustQuery, trustArgs, func(row pgx.Row) (uuid.UUID, error) {
		var id uuid.UUID
		err := row.Scan(&id)
		return id, err
	})
	if err != nil {
		return ServiceSponsorRemoval{}, err
	}
	tag, err := q.Exec(ctx, `UPDATE api_tokens SET revoked_at = clock_timestamp() WHERE principal = $1 AND revoked_at IS NULL
		AND (expires_at IS NULL OR expires_at > now()) AND (sponsor = $2 OR ($3::boolean AND sponsor = ''))`,
		types.ServicePrincipalPrefix+name, sponsor, promote != nil)
	if err != nil {
		return ServiceSponsorRemoval{}, fmt.Errorf("store: revoke the removed sponsor's tokens: %w", err)
	}
	out.TokensRevoked = int(tag.RowsAffected())
	if len(trustIDs) > 0 {
		tag, err = q.Exec(ctx, `UPDATE api_tokens SET revoked_at = clock_timestamp() WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
			AND id IN (SELECT token_id FROM inbound_trust_tokens WHERE trust_id = ANY($1))`, trustIDs)
		if err != nil {
			return ServiceSponsorRemoval{}, fmt.Errorf("store: revoke the removed trusts' tokens: %w", err)
		}
		out.TokensRevoked += int(tag.RowsAffected())
		if out.TrustsRemoved, err = removeInboundTrusts(ctx, q, trustIDs); err != nil {
			return ServiceSponsorRemoval{}, err
		}
	}
	if out.TicketsEnded, err = endSponsorAttachTickets(ctx, q, name, sponsor); err != nil {
		return ServiceSponsorRemoval{}, err
	}
	if out.After, err = getServiceIdentityQ(ctx, q, name); err != nil {
		return ServiceSponsorRemoval{}, err
	}
	return out, nil
}
