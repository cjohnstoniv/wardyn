// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ServiceTokenSchemaV1 names the webhook body of the notice that a service identity's API token is about to expire.
// Like SchemaV1 it is an allowlist: the identity, its sponsor and the expiry are admin-authored or server-minted, the
// token id is cut to its first eight characters, and the token itself is never read.
const ServiceTokenSchemaV1 = "wardyn.service_token.v1"

// serviceTokenEvent is the body's event.
const serviceTokenEvent = "service_token.expiring"

// Error classes the notice worker records on a cancelled row.
const (
	classChannelOptedOut = "channel_opted_out"
	classNotWarnable     = "not_warnable"
)

// serviceTokenActor is the component name on the rows the notice worker writes.
const serviceTokenActor = "wardyn/service-token-notify"

// ServiceTokenChannels lists, in config order, the channels that set service_token_expiring, or nil when
// notifications are off or no channel opts in. The expiry sweep enqueues one outbox row per id.
func ServiceTokenChannels() []string {
	c := active.Load()
	if c == nil {
		return nil
	}
	return c.serviceTokenChannels()
}

func (c *Config) serviceTokenChannels() []string {
	var ids []string
	for _, ch := range c.Channels {
		if ch.ServiceTokenExpiring {
			ids = append(ids, ch.ID)
		}
	}
	return ids
}

// serviceTokenFacts is one notice: the outbox row's facts and the sponsor's email, read at send time.
type serviceTokenFacts struct {
	TokenID      uuid.UUID
	Identity     string
	Sponsor      string
	SponsorEmail string
	ExpiresAt    time.Time
}

type serviceTokenPayload struct {
	Schema          string `json:"schema"`
	DeliveryID      string `json:"delivery_id"`
	Event           string `json:"event"`
	ServiceIdentity string `json:"service_identity"`
	TokenIDPrefix   string `json:"token_id_prefix"`
	ExpiresAt       string `json:"expires_at"`
	DaysLeft        int    `json:"days_left"`
	Sponsor         string `json:"sponsor"`
}

// daysLeft is the whole days from now to expires, never below zero.
func daysLeft(expires, now time.Time) int {
	return max(int(expires.Sub(now)/(24*time.Hour)), 0)
}

// tokenIDPrefix is the first group of the token id: enough to tell the sponsor's tokens apart, never the credential.
func tokenIDPrefix(id uuid.UUID) string { return strings.SplitN(id.String(), "-", 2)[0] }

// buildServiceTokenPayload renders the webhook body for one notice. Every string field is control-stripped, capped
// and masked before encoding, as buildPayload does.
func buildServiceTokenPayload(deliveryID uuid.UUID, f serviceTokenFacts, now time.Time, m secretmask.Masker) ([]byte, error) {
	clean := func(s string) string { return string(m.Mask([]byte(capBytes(stripControl(s))))) }
	return json.Marshal(serviceTokenPayload{
		Schema:          ServiceTokenSchemaV1,
		DeliveryID:      clean(deliveryID.String()),
		Event:           serviceTokenEvent,
		ServiceIdentity: clean(f.Identity),
		TokenIDPrefix:   clean(tokenIDPrefix(f.TokenID)),
		ExpiresAt:       clean(f.ExpiresAt.UTC().Format(time.RFC3339)),
		DaysLeft:        daysLeft(f.ExpiresAt, now),
		Sponsor:         clean(f.Sponsor),
	})
}

// serviceTokenMessage is the chat and mail view of one notice: a fixed title and rows from the same facts as the
// webhook body. It carries no console link.
func serviceTokenMessage(f serviceTokenFacts, now time.Time, m secretmask.Masker) message {
	clean := func(s string) string { return string(m.Mask([]byte(capBytes(stripControl(s))))) }
	return message{Title: "Service identity token expires soon", Rows: [][2]string{
		{"Service identity", clean(f.Identity)},
		{"Sponsor", clean(f.Sponsor)},
		{"Token", clean(tokenIDPrefix(f.TokenID))},
		{"Expires", f.ExpiresAt.UTC().Format("2006-01-02 15:04") + " UTC"},
		{"Days left", strconv.Itoa(daysLeft(f.ExpiresAt, now))},
		{"Next step", "Mint the identity's next token, move its callers to it, then revoke this one."},
	}}
}

// renderServiceToken builds the body this channel's type expects. Mail goes to the sponsor alone, never to the
// channel's fixed to list; render is not called for a sponsor with no valid email (the worker skips the row).
func (ch Channel) renderServiceToken(deliveryID uuid.UUID, f serviceTokenFacts, now time.Time, m secretmask.Masker) ([]byte, error) {
	switch ch.Type {
	case TypeTeams:
		return renderTeams(serviceTokenMessage(f, now, m))
	case TypeSlack:
		return renderSlack(serviceTokenMessage(f, now, m))
	case TypeSMTP:
		sponsorOnly := ch
		sponsorOnly.To = nil
		return sponsorOnly.renderMail(deliveryID, serviceTokenMessage(f, now, m), []recipient{{Role: "sponsor", Email: f.SponsorEmail}})
	}
	return buildServiceTokenPayload(deliveryID, f, now, m)
}

// ServiceTokenWorker delivers due service_token_notifications rows. Every replica runs one beside the approval
// Worker, with its own claim on its own table, and the same channels, senders and retry rule.
type ServiceTokenWorker struct {
	pool     *pgxpool.Pool
	channels map[string]Channel
	masks    *secretmask.Registry
	client   *http.Client
	dead     DeadAudit
}

// NewServiceTokenWorker builds the notice worker from a validated config; see NewWorker. Deps.DeadAudit writes a
// dead notice's service_identity.token_notice.fail row.
func NewServiceTokenWorker(d Deps) *ServiceTokenWorker {
	w := &ServiceTokenWorker{pool: d.Pool, channels: map[string]Channel{}, masks: d.Masks, client: d.Client, dead: d.DeadAudit}
	for _, ch := range d.Config.Channels {
		w.channels[ch.ID] = ch
	}
	if w.client == nil {
		w.client = newClient()
	}
	return w
}

// Run ticks until ctx ends.
func (w *ServiceTokenWorker) Run(ctx context.Context) {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "service token notify: tick failed", slog.String("error", classStore))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// claimedNotice is one notice row this tick holds the lease on.
type claimedNotice struct {
	id       uuid.UUID
	facts    serviceTokenFacts
	channel  string
	attempts int16
	lease    time.Time
	expired  bool
}

// serviceTokenClaimSQL takes at most claimBatch due rows (pending, or sending with a lapsed lease) in one statement,
// as claimSQL does for approvals, from the channels in $3 (those that still set service_token_expiring). A row whose
// token has expired is flagged, never sent.
const serviceTokenClaimSQL = `
WITH due AS (
	SELECT id FROM service_token_notifications
	 WHERE next_attempt_at <= now()
	   AND (state = 'pending' OR (state = 'sending' AND lease_until < now()))
	   AND channel = ANY($3::text[])
	 ORDER BY next_attempt_at
	 LIMIT $1
	 FOR UPDATE SKIP LOCKED
)
UPDATE service_token_notifications n
   SET state = 'sending', lease_until = now() + make_interval(secs => $2), attempts = n.attempts + 1
  FROM due
 WHERE n.id = due.id
RETURNING n.id, n.token_id, n.identity, n.sponsor, n.expires_at, n.channel, n.attempts, n.lease_until,
          now() >= n.expires_at`

// serviceTokenFactsSQL reads, at send time, whether the token is still live, whether it is still warnable by the
// sweep's rule for the identity and its sponsor (db.ServiceTokenAcceptedSQL, and the token's own sponsor is still the
// row's), and the sponsor's email. $1 is the token, $2 the row's sponsor, $3 its identity and $4 the service
// principal prefix.
const serviceTokenFactsSQL = `
SELECT t.revoked_at IS NULL,
       COALESCE(si.name IS NOT NULL AND ` + db.TokenSponsorSQL + ` = $2 AND (` + db.ServiceTokenAcceptedSQL + `), false),
       COALESCE(p.email, '')
  FROM api_tokens t
  LEFT JOIN service_identities si ON si.name = $3 AND t.principal = $4 || si.name
  LEFT JOIN people p ON p.principal = $2
 WHERE t.id = $1`

// serviceTokenCancelOptedOutSQL cancels the rows still to be sent on a channel that no longer sets
// service_token_expiring or no longer exists; $1 is the channels that do. A row another replica holds sending is
// cancelled too: its finalize then changes nothing.
const serviceTokenCancelOptedOutSQL = `
UPDATE service_token_notifications
   SET state = 'cancelled', last_error = $2, last_attempt_at = now(), lease_until = NULL
 WHERE state IN ('pending','sending') AND NOT (channel = ANY($1::text[]))`

// serviceTokenFinalizeSQL is finalizeSQL on this table: a compare-and-set on (id, lease_until).
const serviceTokenFinalizeSQL = `
UPDATE service_token_notifications
   SET state = $3::text, last_error = $4, last_attempt_at = now(), lease_until = NULL,
       sent_at = CASE WHEN $3::text = 'sent' THEN now() ELSE sent_at END,
       next_attempt_at = CASE WHEN $3::text = 'pending' THEN now() + make_interval(secs => $5) ELSE next_attempt_at END
 WHERE id = $1 AND lease_until = $2 AND state = 'sending'`

// Tick cancels the rows of channels that no longer opt in, claims and delivers one batch, then purges old terminal
// rows. It does all three whether or not any channel opts in, so rows outlive neither an opt-out nor the retention. It returns how many rows it claimed.
func (w *ServiceTokenWorker) Tick(ctx context.Context) (int, error) {
	optedIn := make([]string, 0, len(w.channels))
	for id, ch := range w.channels {
		if ch.ServiceTokenExpiring {
			optedIn = append(optedIn, id)
		}
	}
	if _, err := w.pool.Exec(ctx, serviceTokenCancelOptedOutSQL, optedIn, classChannelOptedOut); err != nil {
		return 0, err
	}
	rows, err := w.pool.Query(ctx, serviceTokenClaimSQL, claimBatch, leaseFor.Seconds(), optedIn)
	if err != nil {
		return 0, err
	}
	batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (c claimedNotice, err error) {
		err = r.Scan(&c.id, &c.facts.TokenID, &c.facts.Identity, &c.facts.Sponsor, &c.facts.ExpiresAt, &c.channel, &c.attempts, &c.lease, &c.expired)
		return c, err
	})
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	for _, c := range batch {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.process(ctx, c)
		}()
	}
	wg.Wait()
	_, err = w.pool.Exec(ctx, `
		DELETE FROM service_token_notifications WHERE id IN (
			SELECT id FROM service_token_notifications
			 WHERE state IN ('sent','cancelled','dead') AND last_attempt_at < now() - interval '`+purgeOlderOf+`'
			 LIMIT $1)`, purgeBatch)
	return len(batch), err
}

func (w *ServiceTokenWorker) process(ctx context.Context, c claimedNotice) {
	var live, warnable bool
	err := w.pool.QueryRow(ctx, serviceTokenFactsSQL, c.facts.TokenID, c.facts.Sponsor, c.facts.Identity, types.ServicePrincipalPrefix).
		Scan(&live, &warnable, &c.facts.SponsorEmail)
	switch {
	case errors.Is(err, pgx.ErrNoRows), err == nil && !live:
		w.finalize(ctx, c, outcome{state: types.NotifyCancelled}) // deleted or revoked since: nothing to warn of
		return
	case err == nil && !warnable:
		// Suspended, retired, handed to another sponsor, or cut off since: authentication no longer accepts it.
		w.finalize(ctx, c, outcome{state: types.NotifyCancelled, class: classNotWarnable})
		return
	case err != nil:
		w.finalize(ctx, c, retryOrDead(c.attempts, result{class: classStore, retryable: true}))
		return
	case c.expired:
		w.finalize(ctx, c, outcome{state: types.NotifyDead, class: classExpired})
		return
	}
	ch, ok := w.channels[c.channel]
	if !ok {
		w.finalize(ctx, c, outcome{state: types.NotifyDead, class: classUnknownChannel})
		return
	}
	if ch.Type == TypeSMTP && !validAddress(c.facts.SponsorEmail) {
		// The sponsor has no email to send to: the row is skipped, recorded, and never retried.
		w.finalize(ctx, c, outcome{state: types.NotifyCancelled, class: classNoRecipient})
		return
	}
	now := time.Now()
	body, err := ch.renderServiceToken(c.id, c.facts, now, w.masks.Masker(uuid.Nil))
	if err != nil {
		w.finalize(ctx, c, outcome{state: types.NotifyDead, class: classStore})
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if res := ch.send(sendCtx, w.client, c.id.String(), body, now); res.class != "" {
		w.finalize(ctx, c, retryOrDead(c.attempts, res))
		return
	}
	w.finalize(ctx, c, outcome{state: types.NotifySent})
}

// finalize ends this attempt. A dead row writes its service_identity.token_notice.fail row on the transaction that
// marks it dead, as Worker.finalizeDead does for approval.notify.failed; anything else is one compare-and-set.
func (w *ServiceTokenWorker) finalize(ctx context.Context, c claimedNotice, o outcome) {
	ctx = context.WithoutCancel(ctx) // a shutdown must not strand a finished send as sending
	if o.state == types.NotifyDead {
		if !w.finalizeDead(ctx, c, o) {
			return // left sending, or the lease was reclaimed: a lapsed lease brings the row back
		}
	} else if tag, err := w.pool.Exec(ctx, serviceTokenFinalizeSQL, c.id, c.lease, string(o.state), o.class, o.wait.Seconds()); err != nil || tag.RowsAffected() == 0 {
		return // the lease was reclaimed: the new claimant's result stands
	}
	if o.class != "" {
		slog.WarnContext(ctx, "service token notify: delivery did not succeed",
			slog.String("channel", c.channel), slog.Int("attempts", int(c.attempts)),
			slog.String("state", string(o.state)), slog.String("error", o.class))
	}
}

func (w *ServiceTokenWorker) finalizeDead(ctx context.Context, c claimedNotice, o outcome) bool {
	ev := types.AuditEvent{
		ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: serviceTokenActor,
		Action: "service_identity.token_notice.fail", Target: c.facts.TokenID.String(), Outcome: "failure",
	}
	ev.Data, _ = json.Marshal(map[string]any{
		"service_identity": c.facts.Identity, "channel": c.channel, "attempts": c.attempts, "error": o.class,
	})
	if w.dead.Prepare != nil {
		prepared, err := w.dead.Prepare(ctx, ev)
		if err != nil {
			audit.LogWriteFailure(ctx, ev, err)
			return false
		}
		ev = prepared
	}
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed tx is already closed
	tag, err := tx.Exec(ctx, serviceTokenFinalizeSQL, c.id, c.lease, string(o.state), o.class, o.wait.Seconds())
	if err != nil || tag.RowsAffected() != 1 {
		return false
	}
	if w.dead.Append != nil {
		if err := w.dead.Append(ctx, tx, &ev); err != nil {
			audit.LogWriteFailure(ctx, ev, err)
			return false
		}
	}
	if err := tx.Commit(ctx); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
		return false
	}
	if w.dead.Sink != nil {
		_ = w.dead.Sink.Emit(ctx, ev)
	}
	return true
}
