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

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochStore is the optional store half of RevokeEpoch (PgxStore).
type epochStore interface {
	UnrevokedMints(ctx context.Context, runID uuid.UUID) ([]MintedCredential, error)
	ClaimEpochRevoke(ctx context.Context, runID uuid.UUID, gen int64, jti, kind, targetRevoke string) (EpochClaim, error)
	MarkEpochRevoked(ctx context.Context, runID uuid.UUID, jti, targetRevoke string) error
}

// EpochClaim is a credential's claimed revoke: its audit event's fixed id and time, and the generation holding it.
type EpochClaim struct {
	EventID   uuid.UUID
	EventTime time.Time
	Gen       int64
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
// is not appended twice. A github_token row carries target_revoke (githubRevokeStates): a held token is queued for
// the hand-back worker (RunGitHubTokenRevokes) after the loop, and marked only once that queue landed, so a failed
// queue is retried; RevokeEpoch itself opens no seal and makes no GitHub call. It never denies the run's further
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
	type heldToken struct{ jti, target string }
	var held []heldToken // github_token rows, marked only once their queue landed
	var due []string     // queued, or expired while still held (queue ends it as expired, with no call)
	for _, mc := range minted {
		target := ""
		if types.GrantKind(mc.Kind) == types.GrantGitHubToken {
			if target = states[mc.JTI]; target == "" {
				target = targetRevokeNone
			}
		}
		claim, err := es.ClaimEpochRevoke(ctx, runID, gen, mc.JTI, mc.Kind, target)
		if err != nil {
			return out, fmt.Errorf("broker: claim a pause's credential revoke: %w", err)
		}
		d := map[string]any{
			"jti":       mc.JTI,
			"kind":      mc.Kind,
			"note":      epochRevokeNote(mc.Kind),
			"scope":     "run_pause",
			"pause_gen": claim.Gen,
		}
		if target != "" {
			d["target_revoke"] = target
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
			return out, fmt.Errorf("broker: record a pause's credential revoke row: %w", err)
		}
		if target != "" {
			held = append(held, heldToken{mc.JTI, target})
			if target == targetRevokeQueued || target == sealExpired {
				due = append(due, mc.JTI)
			}
			continue
		}
		if err := es.MarkEpochRevoked(ctx, runID, mc.JTI, ""); err != nil {
			return out, fmt.Errorf("broker: mark a pause's revoked credential: %w", err)
		}
		out.Credentials++
	}
	if len(due) > 0 {
		if qerr := b.queueGitHubRevokes(ctx, runID, due); qerr != nil {
			return out, fmt.Errorf("broker: queue github token revokes: %w", qerr)
		}
	}
	for _, h := range held {
		if err := es.MarkEpochRevoked(ctx, runID, h.jti, h.target); err != nil {
			return out, fmt.Errorf("broker: mark a pause's revoked credential: %w", err)
		}
		out.Credentials++
		if h.target == targetRevokeQueued {
			out.GitHubQueued++
		}
	}
	return out, nil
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
