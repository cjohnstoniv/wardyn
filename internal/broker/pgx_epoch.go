// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"

	"github.com/google/uuid"
)

// unrevokedMintsSQL is the credential.mint half of mintedCredentialsSQL less every jti an earlier stopped pause
// already revoked (run_pause_revoked_jtis). Every broker mint writes its credential.mint row in the mint
// transaction, so the audit half covers every credential handed out. It is bounded to the stopped lineage by the
// caller's generation fence, not by a term here: a mint row carries no presenter jti to filter on.
const unrevokedMintsSQL = `
	SELECT DISTINCT e.data->>'jti' AS jti, COALESCE(g.spec->>'kind', '') AS kind
	  FROM audit_events e
	  LEFT JOIN credential_grants g ON g.run_id = $1 AND g.id::text = e.data->>'grant_id'
	  LEFT JOIN run_pause_revoked_jtis v ON v.run_id = $1 AND v.jti = e.data->>'jti'
	 WHERE e.run_id = $1 AND e.action = 'credential.mint' AND e.outcome = 'success'
	   AND COALESCE(e.data->>'jti', '') <> '' AND v.jti IS NULL`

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

// RecordEpochRevoked records jti as revoked by the stopped pause of generation gen. A jti already recorded keeps
// its first row.
func (s *PgxStore) RecordEpochRevoked(ctx context.Context, runID uuid.UUID, gen int64, jti, kind, targetRevoke string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO run_pause_revoked_jtis (run_id, jti, pause_gen, kind, target_revoke)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, runID, jti, gen, kind, targetRevoke)
	return err
}
