// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// warnableServiceTokenSQL is the rule a token t of service identity si must meet to be warned, with $2 the window in
// seconds: an API token that is not revoked, not yet warned and expires within the window, whose whole lifetime is
// longer than the window (a deployment whose tokens live shorter than it is not warned on every mint), and that
// authentication still accepts. That last part is verifyServiceToken's check, mirrored: the identity is neither
// suspended nor retired (ServiceIdentity.Usable), the token was minted after sponsor_since, the sponsor has no
// deactivated or purged identity row, and no revocation cut of the sponsor or the global one ends it
// (pgSessionRevocations.sessionStatus with no email and epoch -1: ordered by rev_seq when the token recorded one,
// else by time). A token already past its expiry is not warnable.
const warnableServiceTokenSQL = `
t.kind = 'api' AND t.revoked_at IS NULL AND t.expiry_warned_at IS NULL
   AND t.expires_at > now() AND t.expires_at <= now() + make_interval(secs => $2)
   AND t.created_at < t.expires_at - make_interval(secs => $2)
   AND si.suspended_at IS NULL AND si.retired_at IS NULL AND t.created_at > si.sponsor_since
   AND NOT EXISTS (SELECT 1 FROM principal_identities pi WHERE pi.principal = si.sponsor
                    AND (pi.deactivated_at IS NOT NULL OR pi.purged_at IS NOT NULL))
   AND NOT EXISTS (SELECT 1 FROM oidc_session_revocations r WHERE (r.sub = si.sponsor OR r.sub = '')
                    AND CASE WHEN t.rev_seq > 0 THEN r.seq > t.rev_seq ELSE r.revoked_at >= t.created_at END)`

// expiringServiceTokensSQL lists the warnable service identity tokens, soonest expiry first.
const expiringServiceTokensSQL = `
SELECT t.id, si.name, si.sponsor, t.expires_at
  FROM api_tokens t
  JOIN service_identities si ON t.principal = $1 || si.name
 WHERE ` + warnableServiceTokenSQL + `
 ORDER BY t.expires_at
 LIMIT $3`

// markServiceTokenWarnedSQL stamps one listed token warned, re-checking the list's rule on the row, so a token revoked,
// cut off or warned since the list was read changes nothing.
const markServiceTokenWarnedSQL = `
UPDATE api_tokens SET expiry_warned_at = now()
 WHERE id = $1 AND id IN (
	SELECT t.id FROM api_tokens t
	  JOIN service_identities si ON t.principal = $3 || si.name
	 WHERE t.id = $1 AND ` + warnableServiceTokenSQL + `)`

// enqueueServiceTokenNoticeSQL writes the sponsor notice's outbox rows, one per channel in $5, due now. A row the
// token already has for a channel is kept.
const enqueueServiceTokenNoticeSQL = `
INSERT INTO service_token_notifications (id, token_id, identity, sponsor, expires_at, channel, next_attempt_at)
SELECT gen_random_uuid(), $1, $2, $3, $4, c, now()
  FROM unnest($5::text[]) AS c
ON CONFLICT (token_id, channel) DO NOTHING`

// expiringServiceToken is one row of expiringServiceTokensSQL.
type expiringServiceToken struct {
	id        uuid.UUID
	identity  string
	sponsor   string
	expiresAt time.Time
}

// WarnExpiringServiceTokens writes one service_identity.token.expiring audit row for each of at most limit warnable
// service identity API tokens (warnableServiceTokenSQL) that expire within window, and stamps the token warned
// on the row's own transaction, so each token gets one row. On that transaction it also enqueues the sponsor notice for
// each channel that opts in (notify.ServiceTokenChannels); with none, it enqueues nothing. prepare does for the row
// what the recorder chain would (mask, seal), before its transaction opens. A token whose row cannot be prepared or written is left unwarned for
// the next pass. It returns how many tokens it warned.
func (s PG) WarnExpiringServiceTokens(ctx context.Context, window time.Duration, limit int, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (int, error) {
	rows, err := s.Pool.Query(ctx, expiringServiceTokensSQL, types.ServicePrincipalPrefix, window.Seconds(), limit)
	if err != nil {
		return 0, fmt.Errorf("store: list expiring service tokens: %w", err)
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (t expiringServiceToken, err error) {
		err = r.Scan(&t.id, &t.identity, &t.sponsor, &t.expiresAt)
		return t, err
	})
	if err != nil {
		return 0, fmt.Errorf("store: list expiring service tokens: %w", err)
	}
	warned := 0
	for _, t := range due {
		if ctx.Err() != nil {
			return warned, ctx.Err() // the rest wait for the next pass
		}
		data, _ := json.Marshal(map[string]any{"service_identity": t.identity, "sponsor": t.sponsor, "expires_at": t.expiresAt.UTC()})
		ev := types.AuditEvent{
			ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "wardyn/service-token-expiry",
			Action: "service_identity.token.expiring", Target: t.id.String(), Outcome: "success", Data: data,
		}
		if prepare != nil {
			if ev, err = prepare(ctx, ev); err != nil {
				audit.LogWriteFailure(ctx, ev, err)
				continue
			}
		}
		ok, err := s.warnServiceToken(ctx, t, window, &ev, notify.ServiceTokenChannels())
		if err != nil {
			audit.LogWriteFailure(ctx, ev, err)
			continue
		}
		if !ok {
			continue // revoked or warned since the list was read
		}
		warned++
		// The row is written past every recorder chain, so the sinks get it here, after its commit.
		if s.SIEM != nil {
			_ = s.SIEM.Emit(context.WithoutCancel(ctx), ev)
		}
	}
	return warned, nil
}

// warnServiceToken stamps the token warned, enqueues its notice on channels and appends ev on one transaction: the
// token's row lock first, the audit chain lock last, held only to the commit. It reports false, writing nothing, when
// the token no longer qualifies.
func (s PG) warnServiceToken(ctx context.Context, t expiringServiceToken, window time.Duration, ev *types.AuditEvent, channels []string) (bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("store: warn service token: %w", err)
	}
	defer db.Rollback(ctx, tx) // no-op after commit
	tag, err := tx.Exec(ctx, markServiceTokenWarnedSQL, t.id, window.Seconds(), types.ServicePrincipalPrefix)
	if err != nil {
		return false, fmt.Errorf("store: mark service token warned: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	if len(channels) > 0 {
		if _, err := tx.Exec(ctx, enqueueServiceTokenNoticeSQL, t.id, t.identity, t.sponsor, t.expiresAt, channels); err != nil {
			return false, fmt.Errorf("store: enqueue service token notice: %w", err)
		}
	}
	if err := InsertAuditEventTx(ctx, tx, ev); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: commit service token warning: %w", err)
	}
	return true, nil
}
