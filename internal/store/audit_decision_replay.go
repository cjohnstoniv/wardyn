// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A decision row is found again by its run and id, not by its time. The proxy's retry of a decision can reach
// the control plane with a different stored time (a delivery outside the batch window is stamped with the
// receipt time), so the shared replay read-back, which matches id and time, would miss it and store a second
// row. WithDecisionReplay marks the writes of one decision post (a batch, the single post a batch falls back
// to, or a spooled line that carries the mark) for the lookup below. Everything else keeps the shared one.
//
// The guarantee, in the words the changelog uses: a retried decision is stored once if it arrives within the
// window of the first time the control plane stored it. The window is measured on the database clock from the
// first row's recorded_at, which is the first database append, never from a time the sender submitted. A later
// delivery can still store a second row. audit_events rows are never updated, so the window cannot be moved
// by touching a row.

type decisionReplayKey struct{}

type decisionReplay struct {
	window time.Duration
	cutoff time.Time // a test's fixed cutoff, in place of now() - window; zero for none
}

// WithDecisionReplay marks ctx's audit writes as a decision post's: replays (WithAuditReplay) whose existing
// rows are found by (run id, event id) among the rows recorded within window of now on the database clock.
// Events with no run, and a batch that spans runs, use the shared read-back.
func WithDecisionReplay(ctx context.Context, window time.Duration) context.Context {
	return context.WithValue(WithAuditReplay(ctx), decisionReplayKey{}, decisionReplay{window: window})
}

// WithDecisionReplayCutoff replaces the lookup's cutoff (now() - window) with a fixed instant. It exists so a
// test can pass the cutoff beyond a stored row, which pins the documented limit without updating a row.
// It changes nothing on a ctx that is not WithDecisionReplay's.
func WithDecisionReplayCutoff(ctx context.Context, cutoff time.Time) context.Context {
	d, ok := ctx.Value(decisionReplayKey{}).(decisionReplay)
	if !ok {
		return ctx
	}
	d.cutoff = cutoff
	return context.WithValue(ctx, decisionReplayKey{}, d)
}

// DecisionReplayFrom reports whether ctx is a decision post's (WithDecisionReplay), which a spool keeps with
// each line it writes for the post's events.
func DecisionReplayFrom(ctx context.Context) bool {
	_, ok := ctx.Value(decisionReplayKey{}).(decisionReplay)
	return ok
}

// decisionLookupFor is the decision lookup for evs, or nil when ctx is not a decision post's or an event has no
// run or a different run from the first: those take the shared read-back.
func decisionLookupFor(ctx context.Context, evs []*types.AuditEvent) *decisionReplay {
	d, ok := ctx.Value(decisionReplayKey{}).(decisionReplay)
	if !ok || len(evs) == 0 || evs[0].RunID == nil {
		return nil
	}
	for _, ev := range evs {
		if ev.RunID == nil || *ev.RunID != *evs[0].RunID {
			return nil
		}
	}
	return &d
}

// decisionReadBackSQL reads the stored rows of a decision post's events: those of the run with one of the ids
// that were recorded since the cutoff, $3 before now() on the database clock or the fixed $4. The recorded_at
// bound prunes the partitions of audit_events (audit_events_run_event_idx, migration 0435, finds the rows).
// Under the chain lock every earlier writer has committed. seq order makes the first stored row the one
// whose hashes a duplicate takes, as auditReadBackSQL does. The row comes back whole, since the event that
// stands for a held one is the stored row: what the sinks are sent must be what its hash describes.
const decisionReadBackSQL = `
	SELECT id, COALESCE(prev_hash,''), COALESCE(row_hash,''), time, actor_type, actor, action, target, outcome, source_ip, data
	FROM audit_events
	WHERE run_id = $1 AND id = ANY($2::uuid[]) AND recorded_at >= COALESCE($4::timestamptz, now() - $3::interval)
	ORDER BY seq + 0`

// storedDecision is a row decisionReadBackSQL found.
type storedDecision struct {
	id         uuid.UUID
	prev, hash string
	at         time.Time
	actorType  string
	actor      string
	action     string
	target     string
	outcome    string
	sourceIP   string
	data       []byte
}

// dest is the Scan destinations for a row of decisionReadBackSQL.
func (r *storedDecision) dest() []any {
	return []any{&r.id, &r.prev, &r.hash, &r.at, &r.actorType, &r.actor, &r.action, &r.target, &r.outcome, &r.sourceIP, &r.data}
}

// applyTo makes ev the stored row: its hashes and everything they cover. A retry of a decision may carry
// another time than the first delivery did (a delivery outside the batch window is stamped with its arrival),
// and an event sent on to the sinks with the stored hashes must not carry that time.
func (r *storedDecision) applyTo(ev *types.AuditEvent) {
	ev.PrevHash, ev.RowHash = r.prev, r.hash
	ev.Time, ev.ActorType, ev.Actor, ev.Action = r.at.UTC(), types.ActorType(r.actorType), r.actor, r.action
	ev.Target, ev.Outcome, ev.SourceIP, ev.Data = r.target, r.outcome, r.sourceIP, r.data
}

// args are the lookup's run and ids and its two cutoff parameters.
func (d *decisionReplay) args(run uuid.UUID, ids []uuid.UUID) []any {
	cut := pgtype.Timestamptz{}
	if !d.cutoff.IsZero() {
		cut = pgtype.Timestamptz{Time: d.cutoff, Valid: true}
	}
	return []any{run, ids, pgtype.Interval{Microseconds: d.window.Microseconds(), Valid: true}, cut}
}
