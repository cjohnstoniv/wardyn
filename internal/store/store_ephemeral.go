// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Short-lived control-plane handoff row (migration 0026): single-use WS
// attach tickets, durable and shared across every control plane — an
// in-process map can't survive a restart or be seen by a second control
// plane. Consume-once is a single DELETE ... RETURNING, atomic under
// concurrency and across processes.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// hashToken returns hex(sha256(token)) — what's actually stored in every
// *_sha256 credential column this package writes. The raw token never
// reaches SQL, so a live-DB reader (reporting role, hot standby, pg_dump)
// can't read a usable bearer credential off the row.
func hashToken(token string) string {
	return types.TokenDigest(token)
}

// AttachTicket is what one redeemed single-use WS attach ticket carries: the
// run it's bound to, the minting principal (audit attribution), and that
// principal's role at mint time. The ?ticket= WS lane bypasses
// humanOrAdminAuth entirely, so this stamped role is the only signal
// available to re-check owner-or-admin at consume time.
type AttachTicket struct {
	RunID     uuid.UUID
	ActorType types.ActorType
	Principal string
	Role      string
	// Via is the delegated lane the ticket was minted on (#1142), nil
	// otherwise; the ticket lane replays it onto the rows it writes.
	Via *types.DelegationVia
	// AuthorizedAt is when the minting request was admitted, and Email the
	// verified email a session revoke may name ("" on the admin-token and local
	// lanes). Redemption checks both against the revoke cutoff (#1474). A zero
	// AuthorizedAt is a row written before the column existed: never exempt.
	AuthorizedAt time.Time
	Email        string
	// RevSeq is the revocation sequence the minting credential recorded (ReadRevocationSeq); 0 is a
	// row from before it existed, ordered on AuthorizedAt.
	RevSeq int64
	// App is the one UI app a ticket minted for an app opens, and Caller the callers entry of that inbound
	// app the minting person matched (migration 0239); both are empty on any other ticket.
	Caller string
	App    string
	// TokenID is the personal API token the ticket was minted under, and CLISessionID the CLI session whose
	// access token did (migration 0274); uuid.Nil on a console session's or the admin token's ticket. An open
	// terminal asks after the credential on every authority check and closes when it is gone.
	TokenID      uuid.UUID
	CLISessionID uuid.UUID
	// SupportGrant is the support grant a ticket was minted under and SupportExpires when that grant ends
	// (migration 0293); uuid.Nil and the zero time on any other ticket.
	SupportGrant   uuid.UUID
	SupportExpires time.Time
	// Purpose is the one door a ticket opens ("" = the terminal and the UI doors, as before; see the api package's
	// attach_ticket_purpose.go) and Ports the ports a forwarding purpose may reach (migration 0402); "" and nil on
	// every other ticket.
	Purpose string
	Ports   []int
	// SponsorService, when set, is the service identity whose sponsorship admitted this mint. MintAttachTicket then
	// inserts only while that identity is usable and Principal is still its sponsor, holding its row FOR SHARE, and
	// answers ErrServiceIdentityInactive otherwise. Not stored: a redeemed ticket's is always "".
	SponsorService string
}

// MintAttachTicket records one outstanding ticket, expiring at expiresAt, and
// sweeps already-expired rows in the same statement. The sweep compares
// against the caller's clock (now), NOT now(), so a DB clock running ahead
// can't silently delete live tickets.
//
// ponytail: the sweep rides the mint instead of a background worker — the table
// holds only unredeemed tickets inside a 30s TTL, i.e. a handful of rows. Add a
// sweeper (or an expires_at index) only if mint volume ever makes that false.
func (s PG) MintAttachTicket(ctx context.Context, token string, t AttachTicket, now, expiresAt time.Time) error {
	var viaDelegate, viaGrant, tokenID, cliSessionID, supportGrant *uuid.UUID
	var supportExpires *time.Time
	var viaActor []byte
	if t.SupportGrant != uuid.Nil {
		supportGrant = &t.SupportGrant
	}
	if !t.SupportExpires.IsZero() {
		supportExpires = &t.SupportExpires
	}
	if t.TokenID != uuid.Nil {
		tokenID = &t.TokenID
	}
	if t.CLISessionID != uuid.Nil {
		cliSessionID = &t.CLISessionID
	}
	var ports []int32 // NULL when the ticket names none
	for _, p := range t.Ports {
		ports = append(ports, int32(p))
	}
	if t.Via != nil {
		viaDelegate, viaGrant = &t.Via.Delegate, &t.Via.Grant
		var err error
		if viaActor, err = viaActorJSON(t.Via.Actor); err != nil {
			return err
		}
	}
	insert := func(q Querier) error {
		_, err := q.Exec(ctx, `
		WITH swept AS (DELETE FROM attach_tickets WHERE expires_at <= $7)
		INSERT INTO attach_tickets (token_sha256, run_id, actor_type, principal, role, expires_at, via_delegate, via_grant, authorized_at, email, rev_seq, caller, app, via_actor, token_id, cli_session_id, support_grant, support_expires, purpose, ports)
		VALUES ($1, $2, $3, $4, $5, $6, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)`,
			hashToken(token), t.RunID, string(t.ActorType), t.Principal, t.Role, expiresAt, now, viaDelegate, viaGrant,
			t.AuthorizedAt, t.Email, t.RevSeq, t.Caller, t.App, viaActor, tokenID, cliSessionID, supportGrant, supportExpires,
			t.Purpose, ports,
		)
		return err
	}
	var err error
	if t.SponsorService == "" {
		err = insert(s.Pool)
	} else {
		err = s.inTx(ctx, func(q Querier) error {
			var usable bool
			if err := q.QueryRow(ctx, `SELECT suspended_at IS NULL AND retired_at IS NULL
				FROM service_identities WHERE name = $1 FOR SHARE`, t.SponsorService).Scan(&usable); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrServiceIdentityInactive
				}
				return err
			}
			if !usable {
				return ErrServiceIdentityInactive
			}
			// Read after the lock, as a statement of its own, so a removal that committed while this mint waited is seen.
			if _, held, err := serviceSponsorshipSinceQ(ctx, q, t.SponsorService, t.Principal); err != nil {
				return err
			} else if !held {
				return ErrServiceIdentityInactive
			}
			return insert(q)
		})
	}
	if errors.Is(err, ErrServiceIdentityInactive) {
		return err
	}
	if err != nil {
		return fmt.Errorf("store: mint attach ticket: %w", err)
	}
	return nil
}

// ConsumeAttachTicket redeems token exactly once, returning the ticket it
// stood for. The DELETE ... RETURNING is the single-use guarantee: two
// racing redemptions can only have one return a row.
//
// The run-id binding is checked by the CALLER, not here, so a redemption
// against the wrong run still BURNS the ticket (a leaked ticket probed
// against a guessed run must not survive the probe). A miss and an expired
// row are both (ok=false), indistinguishable to the caller.
func (s PG) ConsumeAttachTicket(ctx context.Context, token string, now time.Time) (AttachTicket, bool, error) {
	var t AttachTicket
	var actorType string
	var viaDelegate, viaGrant, tokenID, cliSessionID, supportGrant *uuid.UUID
	var viaActor []byte
	var authorizedAt, supportExpires *time.Time
	var email *string
	var ports []int32 // a NULL column scans to nil
	err := s.Pool.QueryRow(ctx, `
		DELETE FROM attach_tickets
		WHERE token_sha256 = $1 AND expires_at > $2
		RETURNING run_id, actor_type, principal, role, via_delegate, via_grant, authorized_at, email, rev_seq, caller, app, via_actor, token_id, cli_session_id, support_grant, support_expires, purpose, ports`,
		hashToken(token), now,
	).Scan(&t.RunID, &actorType, &t.Principal, &t.Role, &viaDelegate, &viaGrant, &authorizedAt, &email, &t.RevSeq, &t.Caller, &t.App, &viaActor, &tokenID, &cliSessionID, &supportGrant, &supportExpires, &t.Purpose, &ports)
	if errors.Is(err, pgx.ErrNoRows) {
		return AttachTicket{}, false, nil
	}
	if err != nil {
		return AttachTicket{}, false, fmt.Errorf("store: consume attach ticket: %w", err)
	}
	t.ActorType = types.ActorType(actorType)
	for _, p := range ports {
		t.Ports = append(t.Ports, int(p))
	}
	if tokenID != nil {
		t.TokenID = *tokenID
	}
	if cliSessionID != nil {
		t.CLISessionID = *cliSessionID
	}
	if supportGrant != nil {
		t.SupportGrant = *supportGrant
	}
	if supportExpires != nil {
		t.SupportExpires = *supportExpires
	}
	if authorizedAt != nil {
		t.AuthorizedAt = *authorizedAt
	}
	if email != nil {
		t.Email = *email
	}
	if viaDelegate != nil && viaGrant != nil {
		t.Via = &types.DelegationVia{Delegate: *viaDelegate, Grant: *viaGrant}
		if t.Via.Actor, err = scanViaActor(viaActor); err != nil {
			return AttachTicket{}, false, err
		}
	}
	return t, true, nil
}

// EphemeralSweeper deletes the short-lived rows (attach tickets, delegated tokens, POST /runs
// Idempotency-Keys) that have expired. Deliberately NOT part of Store, like RunLayoutStore: the mint path sweeps only on the next
// mint, so on a quiet install an expired row would keep its principal and email until then.
type EphemeralSweeper interface {
	SweepExpiredEphemeral(ctx context.Context, now time.Time) (int64, error)
}

var _ EphemeralSweeper = PG{}

// SweepExpiredEphemeral deletes every attach ticket, delegated token and Idempotency-Key that expired at or before now
// (the caller's clock, as the mint-time sweeps compare) and returns how many rows went.
func (s PG) SweepExpiredEphemeral(ctx context.Context, now time.Time) (int64, error) {
	var total int64
	for _, q := range []string{
		`DELETE FROM attach_tickets WHERE expires_at <= $1`,
		`DELETE FROM delegated_tokens WHERE expires_at <= $1`,
		`DELETE FROM run_create_keys WHERE expires_at <= $1`,
	} {
		tag, err := s.Pool.Exec(ctx, q, now)
		if err != nil {
			return total, fmt.Errorf("store: sweep expired ephemeral rows: %w", err)
		}
		total += tag.RowsAffected()
	}
	return total, nil
}
