// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// unrevokedMintsSQL is the credential.mint half of mintedCredentialsSQL less every jti a stopped pause already
// revoked (a run_pause_revoked_jtis row whose audit event was accepted); a claimed row whose event was not is listed
// again. Every broker mint writes its credential.mint row in the mint
// transaction, so the audit half covers every credential handed out. It is bounded to the stopped lineage by the
// caller's generation fence, not by a term here: a mint row carries no presenter jti to filter on.
const unrevokedMintsSQL = `
	SELECT DISTINCT e.data->>'jti' AS jti, COALESCE(g.spec->>'kind', '') AS kind
	  FROM audit_events e
	  LEFT JOIN credential_grants g ON g.run_id = $1 AND g.id::text = e.data->>'grant_id'
	  LEFT JOIN run_pause_revoked_jtis v ON v.run_id = $1 AND v.jti = e.data->>'jti'
	 WHERE e.run_id = $1 AND e.action = 'credential.mint' AND e.outcome = 'success'
	   AND COALESCE(e.data->>'jti', '') <> '' AND (v.jti IS NULL OR NOT v.audited)`

// UnrevokedMints lists every credential the run minted that no stopped pause revoked yet, with its grant kind.
func (s *PgxStore) UnrevokedMints(ctx context.Context, runID uuid.UUID) ([]MintedCredential, error) {
	rows, err := s.Pool.Query(ctx, unrevokedMintsSQL, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MintedCredential
	for rows.Next() {
		var mc MintedCredential
		if err := rows.Scan(&mc.JTI, &mc.Kind); err != nil {
			return nil, err
		}
		out = append(out, mc)
	}
	return out, rows.Err()
}

// claimEpochRevokeSQL claims jti for the stopped pause of generation $3 with a fresh event id and time, or returns
// the claim already stored, so every retry writes the same audit event.
const claimEpochRevokeSQL = `
WITH ins AS (INSERT INTO run_pause_revoked_jtis (run_id, jti, pause_gen, kind, target_revoke, event_id, event_time)
             VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (run_id, jti) DO NOTHING
             RETURNING event_id, event_time, pause_gen)
SELECT event_id, event_time, pause_gen FROM ins
UNION ALL
SELECT event_id, event_time, pause_gen FROM run_pause_revoked_jtis
 WHERE run_id = $1 AND jti = $2 AND NOT EXISTS (SELECT 1 FROM ins)`

// ClaimEpochRevoke claims jti's revoke for generation gen before its audit event is written, and returns the event's
// id and time and the generation that holds the claim (an earlier one, when its event was never accepted).
func (s *PgxStore) ClaimEpochRevoke(ctx context.Context, runID uuid.UUID, gen int64, jti, kind, targetRevoke string) (EpochClaim, error) {
	var c EpochClaim
	err := s.Pool.QueryRow(ctx, claimEpochRevokeSQL, runID, jti, gen, kind, targetRevoke, uuid.New(),
		time.Now().UTC().Truncate(time.Microsecond)).Scan(&c.EventID, &c.EventTime, &c.Gen)
	return c, err
}

// MarkEpochRevoked records that jti's revoke event was accepted, and for a github_token its target_revoke once its
// hand-back was queued, so no later pass lists it.
func (s *PgxStore) MarkEpochRevoked(ctx context.Context, runID uuid.UUID, jti, targetRevoke string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE run_pause_revoked_jtis SET audited = true, target_revoke = COALESCE(NULLIF($3, ''), target_revoke)
		WHERE run_id = $1 AND jti = $2`, runID, jti, targetRevoke)
	return err
}
