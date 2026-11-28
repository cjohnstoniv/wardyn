// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochStore is the optional store half of RevokeEpoch (PgxStore).
type epochStore interface {
	UnrevokedMints(ctx context.Context, runID uuid.UUID) ([]MintedCredential, error)
	ClaimEpochRevoke(ctx context.Context, runID uuid.UUID, gen int64, jti, kind, targetRevoke string) (EpochClaim, error)
	MarkEpochRevoked(ctx context.Context, runID uuid.UUID, jti string) error
}

// EpochClaim is a credential's claimed revoke: its audit event's fixed id and time, the generation holding it and
// its stored target_revoke.
type EpochClaim struct {
	EventID   uuid.UUID
	EventTime time.Time
	Gen       int64
	Target    string // the target_revoke stored at the claim; targetRevokePending until queueForPause stores it
}

var _ epochStore = (*PgxStore)(nil)

// errEpochRevokeUnsupported is RevokeEpoch's answer on a store that cannot list or record a pause's revoke.
var errEpochRevokeUnsupported = errors.New("broker: this store cannot revoke a stopped pause's credentials")

// EpochRevoke is what RevokeEpoch did: the credentials it recorded as revoked, and the GitHub tokens it queued for
// hand-back.
type EpochRevoke struct {
	Credentials, GitHubQueued int
}

// epochNoteLead opens every epochRevokeNote.
const epochNoteLead = "Recorded at a stopped pause: the run's token from before the pause is refused at every door, so it mints nothing more. "

// epochRevokeNote is the per-kind story of a stopped pause's revoke row. revokeNote's sentences rely on the
// identity denylist, which a pause never sets, so a pause row carries its own.
func epochRevokeNote(kind string) string {
	switch types.GrantKind(kind) {
	case types.GrantGitHubToken:
		return epochNoteLead + "The token is handed back to GitHub by a background worker when a sealed copy exists; see target_revoke."
	case types.GrantGitPAT, types.GrantSSHKey:
		return epochNoteLead + "The secret still works where the sandbox copied it; rotate it at the forge."
	case types.GrantAPIKey:
		return epochNoteLead + "The value stays in the proxy, which was stopped."
	default:
		return epochNoteLead + "Nothing invalidates it at its target before its own expiry."
	}
}

// RevokeEpoch revokes what run runID minted since its last stopped pause, for the pause of generation gen. Each
// unrevoked mint is claimed with a fixed event id and time, gets its credential.revoke row (scope run_pause), and is
// marked only once the audit store accepted or spooled that row; a refused row returns the error with the mint still
// listed. The caller marks ctx as an audit replay (store.WithAuditReplay), so a retry's row with the same id and time
// is not appended twice. A github_token row carries target_revoke: one ended or unsealed when read is claimed with
// that answer (githubRevokeStates); one still held is claimed pending, asked for after the loop (queueForPause, for
// the hand-back worker RunGitHubTokenRevokes), and audited with what the queue stored, queued or expired, so a
// failed queue is retried and a retry replays the stored answer whatever the worker did since. RevokeEpoch itself
// opens no seal and makes no GitHub call. GitHubQueued counts the rows marked this call whose stored answer is
// queued. It never denies the run's further
// mints: the run token from before the pause is refused at the doors instead, and a resumed or moved run mints on its
// fresh one.
func (b *Broker) RevokeEpoch(ctx context.Context, runID uuid.UUID, gen int64) (EpochRevoke, error) {
	es, ok := b.db.(epochStore)
	if !ok {
		return EpochRevoke{}, errEpochRevokeUnsupported
	}
	minted, err := es.UnrevokedMints(ctx, runID)
	if err != nil {
		return EpochRevoke{}, fmt.Errorf("broker: list a pause's unrevoked mints: %w", err)
	}
	states, err := b.epochGitHubStates(ctx, runID, minted)
	if err != nil {
		return EpochRevoke{}, err
	}
	actor := spiffeForRun(b.trustDomain, runID)
	var out EpochRevoke
	type askedToken struct {
		mc    MintedCredential
		claim EpochClaim
	}
	var asked []askedToken // github_token rows whose hand-back is asked for, audited once its outcome is stored
	for _, mc := range minted {
		target := ""
		if types.GrantKind(mc.Kind) == types.GrantGitHubToken {
			switch target = states[mc.JTI]; target {
			case "":
				target = targetRevokeNone
			case targetRevokeQueued, sealExpired: // still held when read: the queue says which it was
				target = targetRevokePending
			}
		}
		claim, err := es.ClaimEpochRevoke(ctx, runID, gen, mc.JTI, mc.Kind, target)
		if err != nil {
			return out, fmt.Errorf("broker: claim a pause's credential revoke: %w", err)
		}
		if claim.Target == targetRevokePending {
			asked = append(asked, askedToken{mc, claim})
			continue
		}
		if err := b.epochRevoked(ctx, es, runID, actor, mc, claim, &out); err != nil {
			return out, err
		}
	}
	if len(asked) == 0 {
		return out, nil
	}
	if b.tokenSeal == nil {
		return out, errors.New("broker: a pause's github token hand-back is pending, and this broker has no token seal")
	}
	jtis := make([]string, len(asked))
	for i, a := range asked {
		jtis[i] = a.mc.JTI
	}
	got, err := b.tokenSeal.queueForPause(ctx, runID, jtis)
	if err != nil {
		return out, fmt.Errorf("broker: queue github token revokes: %w", err)
	}
	select { // wake the hand-back worker, or leave a wake already pending
	case b.revokeKick <- struct{}{}:
	default:
	}
	for _, a := range asked {
		if a.claim.Target = got[a.mc.JTI]; a.claim.Target == "" || a.claim.Target == targetRevokePending {
			return out, fmt.Errorf("broker: no hand-back outcome stored for a pause's github token %s", a.mc.JTI)
		}
		if err := b.epochRevoked(ctx, es, runID, actor, a.mc, a.claim, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// epochRevoked writes mc's credential.revoke row with its claim's id, time and stored target_revoke, then marks it
// and counts it in out: a retry writes the same row and counts what the first pass recorded.
func (b *Broker) epochRevoked(ctx context.Context, es epochStore, runID uuid.UUID, actor string, mc MintedCredential, claim EpochClaim, out *EpochRevoke) error {
	d := map[string]any{
		"jti":       mc.JTI,
		"kind":      mc.Kind,
		"note":      epochRevokeNote(mc.Kind),
		"scope":     "run_pause",
		"pause_gen": claim.Gen,
	}
	if claim.Target != "" {
		d["target_revoke"] = claim.Target
	}
	data, _ := json.Marshal(d)
	ev := types.AuditEvent{
		ID:        claim.EventID,
		Time:      claim.EventTime,
		RunID:     &runID,
		ActorType: types.ActorSystem,
		Actor:     "wardyn-broker",
		Action:    "credential.revoke",
		Target:    actor,
		Outcome:   "success",
		Data:      data,
	}
	if err := b.audit.Record(ctx, ev); err != nil && !errors.Is(err, audit.ErrSpooled) {
		audit.LogWriteFailure(ctx, ev, err)
		return fmt.Errorf("broker: record a pause's credential revoke row: %w", err)
	}
	if err := es.MarkEpochRevoked(ctx, runID, mc.JTI); err != nil {
		return fmt.Errorf("broker: mark a pause's revoked credential: %w", err)
	}
	out.Credentials++
	if claim.Target == targetRevokeQueued {
		out.GitHubQueued++
	}
	return nil
}

// epochGitHubStates answers target_revoke for each github_token among minted, read only (githubRevokeStates). It is
// nil with no token seal, where every such row is none and the token lives to GitHub's own expiry. A failed read
// returns before any row is written, so the next call writes each once.
func (b *Broker) epochGitHubStates(ctx context.Context, runID uuid.UUID, minted []MintedCredential) (map[string]string, error) {
	if b.tokenSeal == nil {
		return nil, nil
	}
	var jtis []string
	for _, mc := range minted {
		if types.GrantKind(mc.Kind) == types.GrantGitHubToken {
			jtis = append(jtis, mc.JTI)
		}
	}
	if len(jtis) == 0 {
		return nil, nil
	}
	states, err := b.githubRevokeStates(ctx, runID, jtis)
	if err != nil {
		return nil, fmt.Errorf("broker: read sealed github tokens: %w", err)
	}
	return states, nil
}

// targetRevokePending is a stopped pause's claim on a github_token whose hand-back it asks for; queueForPause replaces
// it with what happened, in the transaction that asks. It never reaches an audit row.
const targetRevokePending = "pending"

// queueForPause asks for the hand-back of runID's jtis for a stopped pause and, in the same transaction, writes what
// happened onto each one's pause revoke claim still at targetRevokePending: queued, when the token is now due (this
// call or the run's end asked); expired, when it ran out before anyone asked; or the outcome a row already ended
// with. It answers every jti's stored target_revoke, so a retry replays what its first pass recorded, whatever the
// worker has done since.
func (s *TokenSeal) queueForPause(ctx context.Context, runID uuid.UUID, jtis []string) (map[string]string, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer db.Rollback(ctx, tx)
	if _, err := tx.Exec(ctx, `UPDATE run_github_token_seals SET ended_at = now(), ended_outcome = 'expired', sealed = '\x'::bytea,
		revoke_due_at = NULL, next_attempt_at = NULL
		WHERE run_id = $1 AND jti = ANY($2) AND ended_at IS NULL AND revoke_due_at IS NULL AND expires_at <= now()`,
		runID, jtis); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE run_github_token_seals SET revoke_due_at = now(), next_attempt_at = now()
		WHERE run_id = $1 AND jti = ANY($2) AND ended_at IS NULL AND revoke_due_at IS NULL`, runID, jtis); err != nil {
		return nil, err
	}
	// A seal row gone by now was swept, which only happens past its expiry.
	if _, err := tx.Exec(ctx, `UPDATE run_pause_revoked_jtis p SET target_revoke = COALESCE(
			(SELECT COALESCE(s.ended_outcome, CASE WHEN s.revoke_due_at IS NOT NULL THEN 'queued' END)
			   FROM run_github_token_seals s WHERE s.run_id = p.run_id AND s.jti = p.jti), 'expired')
		WHERE p.run_id = $1 AND p.jti = ANY($2) AND p.target_revoke = $3`, runID, jtis, targetRevokePending); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT jti, target_revoke FROM run_pause_revoked_jtis WHERE run_id = $1 AND jti = ANY($2)`, runID, jtis)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(jtis))
	for rows.Next() {
		var jti, target string
		if err := rows.Scan(&jti, &target); err != nil {
			rows.Close()
			return nil, err
		}
		out[jti] = target
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}
