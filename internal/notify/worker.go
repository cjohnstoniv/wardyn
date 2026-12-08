// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	tickEvery    = 15 * time.Second
	claimBatch   = 50
	leaseFor     = 60 * time.Second // longer than sendTimeout, so a live send never loses its lease
	sendTimeout  = 10 * time.Second
	maxAttempts  = 5
	sendExpiry   = time.Hour // a reminder that arrives hours late is noise
	purgeBatch   = 500
	purgeOlderOf = "30 days"
)

// retryBackoff is the wait after the nth failed attempt (index n-1); the fifth failure is dead.
var retryBackoff = [maxAttempts - 1]time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

// jitter spreads a retry wait by +-20%, so rows that failed in one burst (a chat webhook answering 429)
// do not all come due on the same tick and burst again. A variable so a test can pin it.
var jitter = func(d time.Duration) time.Duration { return d * time.Duration(80+rand.IntN(41)) / 100 }

// Worker delivers due outbox rows. Every replica runs one: SKIP LOCKED keeps replicas off each other's
// rows and the lease is what recovers a row whose replica died mid-send.
type Worker struct {
	pool     *pgxpool.Pool
	channels map[string]Channel
	cfg      *Config
	console  string
	masks    *secretmask.Registry
	client   *http.Client
	dead     DeadAudit
}

// Deps are the worker's collaborators. Client is optional (tests inject one that trusts their server).
type Deps struct {
	Pool   *pgxpool.Pool
	Config *Config
	Masks  *secretmask.Registry
	Client *http.Client
	// DeadAudit writes a dead notification's audit row on the transaction that marks it dead.
	DeadAudit DeadAudit
}

// DeadAudit writes a dead notification's approval.notify.failed row on the transaction that marks the row
// dead. That write is past the audit recorder chain, so DeadAudit does what the chain would: Prepare stamps,
// masks and seals the event before the transaction opens, Append writes it on the transaction, and Sink gets
// it once the transaction commits. cmd/wardynd supplies all three (notifyDeadAudit); with a nil Append no row
// is written, as emit writes none with no recorder installed.
type DeadAudit struct {
	Prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error)
	Append  func(context.Context, pgx.Tx, *types.AuditEvent) error
	Sink    audit.Sink
}

// NewWorker builds a worker from a validated config. Call it after boot has applied the trusted CA, so
// the cloned transport carries it.
func NewWorker(d Deps) *Worker {
	w := &Worker{pool: d.Pool, channels: map[string]Channel{}, cfg: d.Config, console: d.Config.ConsoleURL, masks: d.Masks, client: d.Client, dead: d.DeadAudit}
	for _, ch := range d.Config.Channels {
		w.channels[ch.ID] = ch
	}
	if w.client == nil {
		w.client = newClient()
	}
	return w
}

// Run ticks until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "approval notify: tick failed", slog.String("error", classStore))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// claimed is one row this tick holds the lease on.
type claimed struct {
	id         uuid.UUID
	approvalID uuid.UUID
	tier       int16
	channel    string
	attempts   int16
	lease      time.Time
	expired    bool
}

// claimSQL takes at most claimBatch due rows (pending, or sending with a lapsed lease) in one
// statement, so no row is claimed without its lease being written.
const claimSQL = `
WITH due AS (
	SELECT id FROM approval_notifications
	 WHERE next_attempt_at <= now()
	   AND (state = 'pending' OR (state = 'sending' AND lease_until < now()))
	 ORDER BY next_attempt_at
	 LIMIT $1
	 FOR UPDATE SKIP LOCKED
)
UPDATE approval_notifications n
   SET state = 'sending', lease_until = now() + make_interval(secs => $2), attempts = n.attempts + 1
  FROM due
 WHERE n.id = due.id
RETURNING n.id, n.approval_id, n.tier, n.channel, n.attempts, n.lease_until,
          now() > n.due_at + make_interval(secs => $3)`

// Tick claims and delivers one batch, then purges old terminal rows. It returns how many rows it
// claimed.
func (w *Worker) Tick(ctx context.Context) (int, error) {
	rows, err := w.pool.Query(ctx, claimSQL, claimBatch, leaseFor.Seconds(), sendExpiry.Seconds())
	if err != nil {
		return 0, err
	}
	batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (c claimed, err error) {
		err = r.Scan(&c.id, &c.approvalID, &c.tier, &c.channel, &c.attempts, &c.lease, &c.expired)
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
		DELETE FROM approval_notifications WHERE id IN (
			SELECT id FROM approval_notifications
			 WHERE state IN ('sent','cancelled','dead') AND last_attempt_at < now() - interval '`+purgeOlderOf+`'
			 LIMIT $1)`, purgeBatch)
	return len(batch), err
}

// factsQuery is the facts read, a variable so a test can make it fail.
var factsQuery = factsSQL

const factsSQL = `
SELECT a.state, a.kind, a.requested_at, a.run_id, r.created_by, COALESCE(p.email, ''),
       r.unit_id, COALESCE(gp.name, ''), gp.contact,
       (SELECT min(n.due_at) FROM approval_notifications n
         WHERE n.approval_id = a.id AND n.tier > $2 AND n.due_at > now())
  FROM approvals a
  JOIN agent_runs r ON r.id = a.run_id
  LEFT JOIN people p ON p.principal = r.created_by
  LEFT JOIN governance_units gp ON gp.id = r.unit_id
 WHERE a.id = $1`

// loadFacts also returns the leaf profile's stored contact, raw: it is read only to resolve a
// profile_contact target and is never sent as is. NextTierDueAt is read relative to tier, the claimed
// row's tier.
func (w *Worker) loadFacts(ctx context.Context, approvalID uuid.UUID, tier int16) (approvalFacts, []byte, error) {
	f := approvalFacts{ApprovalID: approvalID}
	var contact []byte
	err := w.pool.QueryRow(ctx, factsQuery, approvalID, tier).Scan(
		&f.State, &f.Kind, &f.RequestedAt, &f.RunID, &f.Principal, &f.Email, &f.UnitID, &f.UnitName, &contact, &f.NextTierDueAt)
	return f, contact, err
}

// recipients resolves the notify targets of the tier this row belongs to. The route is found again
// from the approval's kind and leaf profile, which the boot config fixes, so it is the route Plan
// used. A target with no address is skipped. profile_contact takes policyref.Project's Email, which
// re-validates the stored contact and drops a field that no longer passes.
//
// unitAdmins is the unit_admins target's addresses, read by the caller; only user-subject grants on
// the run's unit chain are in it.
func (w *Worker) recipients(c claimed, f approvalFacts, contact []byte, unitAdmins []string) []recipient {
	r := w.cfg.route(f.Kind, f.UnitID)
	if r == nil || int(c.tier) >= len(r.Tiers) || !slices.Contains(r.Tiers[c.tier].Channels, c.channel) {
		return nil
	}
	var out []recipient
	for _, target := range r.Tiers[c.tier].Notify {
		if target == TargetUnitAdmins {
			for _, e := range unitAdmins {
				if e != "" {
					out = append(out, recipient{Role: target, Email: e})
				}
			}
			continue
		}
		var email string
		switch target {
		case TargetRunOwner:
			email = f.Email
		case TargetProfileContact:
			var ct policyref.Contact
			if len(contact) > 0 && json.Unmarshal(contact, &ct) == nil {
				if ref := policyref.Project(policyref.SourceUnit, f.UnitName, &ct); ref != nil {
					email = ref.Email
				}
			}
		}
		if email != "" {
			out = append(out, recipient{Role: target, Email: email})
		}
	}
	return out
}

// outcome is how a claimed row ends this attempt.
type outcome struct {
	state types.ApprovalNotifyState
	class string
	wait  time.Duration // next attempt delay, for state pending
}

func (w *Worker) process(ctx context.Context, c claimed) {
	facts, contact, err := w.loadFacts(ctx, c.approvalID, c.tier)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		w.finalize(ctx, c, nil, outcome{state: types.NotifyCancelled})
		return
	case err != nil:
		w.finalize(ctx, c, nil, w.failed(c, result{class: classStore, retryable: true}))
		return
	case facts.State != types.ApprovalPending:
		w.finalize(ctx, c, &facts, outcome{state: types.NotifyCancelled})
		return
	case c.expired:
		w.finalize(ctx, c, &facts, outcome{state: types.NotifyDead, class: classExpired})
		return
	}
	ch, ok := w.channels[c.channel]
	if !ok {
		w.finalize(ctx, c, &facts, outcome{state: types.NotifyDead, class: classUnknownChannel})
		return
	}
	var admins []string
	if r := w.cfg.route(facts.Kind, facts.UnitID); r != nil && int(c.tier) < len(r.Tiers) && slices.Contains(r.Tiers[c.tier].Notify, TargetUnitAdmins) {
		if admins, err = w.unitAdminEmails(ctx, facts.UnitID); err != nil {
			w.finalize(ctx, c, &facts, w.failed(c, result{class: classStore, retryable: true}))
			return
		}
	}
	facts.Recipients = w.recipients(c, facts, contact, admins)
	facts.RedactRequester = ch.RedactRequester
	body, err := ch.render(c.id, c.tier, facts, w.console, w.masks.Masker(facts.RunID))
	if errors.Is(err, errNoRecipient) {
		w.finalize(ctx, c, &facts, outcome{state: types.NotifyDead, class: classNoRecipient})
		return
	}
	if err != nil {
		w.finalize(ctx, c, &facts, outcome{state: types.NotifyDead, class: classStore})
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	res := ch.send(sendCtx, w.client, c.id.String(), body, time.Now())
	if res.class == "" {
		w.finalize(ctx, c, &facts, outcome{state: types.NotifySent})
		return
	}
	w.finalize(ctx, c, &facts, w.failed(c, res))
}

// failed turns a failed send into a retry or a dead row.
func (w *Worker) failed(c claimed, res result) outcome {
	return retryOrDead(c.attempts, res)
}

// retryOrDead is the retry rule both outboxes share: a non-retryable failure, or the maxAttempts-th, is dead; any
// other waits its jittered backoff.
func retryOrDead(attempts int16, res result) outcome {
	if !res.retryable || int(attempts) >= maxAttempts {
		return outcome{state: types.NotifyDead, class: res.class}
	}
	return outcome{state: types.NotifyPending, class: res.class, wait: jitter(retryBackoff[attempts-1])}
}

// finalizeSQL is a compare-and-set on (id, lease_until): a replica whose lease was reclaimed cannot
// overwrite the new claimant's result. Every finalise stamps last_attempt_at.
const finalizeSQL = `
UPDATE approval_notifications
   SET state = $3::text, last_error = $4, last_attempt_at = now(), lease_until = NULL,
       sent_at = CASE WHEN $3::text = 'sent' THEN now() ELSE sent_at END,
       next_attempt_at = CASE WHEN $3::text = 'pending' THEN now() + make_interval(secs => $5) ELSE next_attempt_at END
 WHERE id = $1 AND lease_until = $2 AND state = 'sending'`

func (w *Worker) finalize(ctx context.Context, c claimed, facts *approvalFacts, o outcome) {
	// A canceled parent context (shutdown) must not strand a finished send as "sending" until the lease lapses.
	ctx = context.WithoutCancel(ctx)
	if o.state == types.NotifyDead {
		ev := types.AuditEvent{
			ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: auditActor,
			Action: "approval.notify.failed", Target: c.approvalID.String(), Outcome: "failure",
		}
		ev.Data, _ = json.Marshal(map[string]any{
			"approval_id": c.approvalID, "channel": c.channel, "tier": c.tier, "attempts": c.attempts, "error": o.class,
		})
		if !w.finalizeDead(ctx, c, facts, o, ev) {
			return // left sending, or the lease was reclaimed: a lapsed lease brings the row back
		}
	} else if tag, err := w.pool.Exec(ctx, finalizeSQL, c.id, c.lease, string(o.state), o.class, o.wait.Seconds()); err != nil || tag.RowsAffected() == 0 {
		return // the lease was reclaimed: the new claimant's result stands
	}
	if o.class != "" {
		slog.WarnContext(ctx, "approval notify: delivery did not succeed",
			slog.String("channel", c.channel), slog.Int("tier", int(c.tier)), slog.Int("attempts", int(c.attempts)),
			slog.String("state", string(o.state)), slog.String("error", o.class))
	}
	if o.state == types.NotifyDead {
		counters.addFailed(c.channel)
	}
}

// finalizeDead marks c dead and appends ev, its approval.notify.failed row, in one transaction, ev only when
// the lease compare-and-set changed exactly this row: a replica whose lease was reclaimed writes neither, and
// one that fails or stops before the commit leaves the row sending for its lapsed lease to bring back. The
// compare-and-set's row lock comes first and the audit chain lock last, held only to the commit, the order
// the broker's mint keeps (insertAuditEventTx). It reports whether both committed.
func (w *Worker) finalizeDead(ctx context.Context, c claimed, facts *approvalFacts, o outcome, ev types.AuditEvent) bool {
	// The row names the approval's run: from the facts when they were read, else read here (none when the
	// approval is gone, and then the compare-and-set below finds no row either).
	if facts != nil {
		ev.RunID = &facts.RunID
	} else {
		var runID uuid.UUID
		switch err := w.pool.QueryRow(ctx, `SELECT run_id FROM approvals WHERE id = $1`, c.approvalID).Scan(&runID); {
		case err == nil:
			ev.RunID = &runID
		case !errors.Is(err, pgx.ErrNoRows):
			return false // the run cannot be read now: try again once the lease lapses
		}
	}
	// Prepared before the transaction opens, so an open transaction never waits for a second connection.
	if w.dead.Prepare != nil {
		prepared, err := w.dead.Prepare(ctx, ev)
		if err != nil {
			audit.LogWriteFailure(ctx, ev, err)
			return false
		}
		ev = prepared
	}
	// Read committed is pinned, as store.InsertAuditEvent pins it: the audit chain's head is read inside this
	// transaction.
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed tx is already closed
	tag, err := tx.Exec(ctx, finalizeSQL, c.id, c.lease, string(o.state), o.class, o.wait.Seconds())
	if err != nil || tag.RowsAffected() != 1 {
		return false // the lease was reclaimed: the new claimant's result stands and this attempt is not audited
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
		_ = w.dead.Sink.Emit(ctx, ev) // after the commit and best effort, as for the broker's mint row
	}
	return true
}
