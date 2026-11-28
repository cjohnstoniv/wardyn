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
	MarkEpochRevoked(ctx context.Context, runID uuid.UUID, jti string) error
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
// is not appended twice. It never denies the run's further mints: the run token from before the pause is refused at
// the doors instead, and a resumed or moved run mints on its fresh one.
func (b *Broker) RevokeEpoch(ctx context.Context, runID uuid.UUID, gen int64) (EpochRevoke, error) {
	es, ok := b.db.(epochStore)
	if !ok {
		return EpochRevoke{}, errEpochRevokeUnsupported
	}
	minted, err := es.UnrevokedMints(ctx, runID)
	if err != nil {
		return EpochRevoke{}, fmt.Errorf("broker: list a pause's unrevoked mints: %w", err)
	}
	actor := spiffeForRun(b.trustDomain, runID)
	var out EpochRevoke
	for _, mc := range minted {
		claim, err := es.ClaimEpochRevoke(ctx, runID, gen, mc.JTI, mc.Kind, "")
		if err != nil {
			return out, fmt.Errorf("broker: claim a pause's credential revoke: %w", err)
		}
		data, _ := json.Marshal(map[string]any{
			"jti":       mc.JTI,
			"kind":      mc.Kind,
			"note":      epochRevokeNote(mc.Kind),
			"scope":     "run_pause",
			"pause_gen": claim.Gen,
		})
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
		if err := es.MarkEpochRevoked(ctx, runID, mc.JTI); err != nil {
			return out, fmt.Errorf("broker: mark a pause's revoked credential: %w", err)
		}
		out.Credentials++
	}
	return out, nil
}
