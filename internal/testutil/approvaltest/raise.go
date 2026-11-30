// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package approvaltest holds the test helper that raises an approval as a run's proxy. It is its own
// package because internal/audit's tests import internal/testutil, so testutil importing audit would be a
// test import cycle.
package approvaltest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
)

// RaiseCtx is ctx with the run token of runID added: the token the run's own proxy raises an approval
// under, for a test (agent_runs.token_jti, or "test-proxy" when it is unset). Every value ctx already
// carries is kept. When the run has no proxy start row at all it also records an enforced start of the
// run's current generation, so the raise gate stamps the row under either choice of decision 9 (G9
// design §5). Call it on the test's goroutine, once per run, before any concurrent writer starts.
func RaiseCtx(ctx context.Context, t testing.TB, pool *pgxpool.Pool, runID uuid.UUID) context.Context {
	t.Helper()
	var jti string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(NULLIF(token_jti, ''), 'test-proxy') FROM agent_runs WHERE id = $1`, runID).Scan(&jti); err != nil {
		t.Fatalf("approvaltest: read run %s token: %v", runID, err)
	}
	// The generation is migration 0292's expression: the last policy_generations entry not abandoned, 1 when
	// there is none. The conflict clause is on run_proxy_starts' primary key, so two callers racing on one run
	// both succeed; WHERE NOT EXISTS alone does not guarantee that.
	if _, err := pool.Exec(ctx, `INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state, confirmed_at)
SELECT r.id,
       COALESCE((SELECT (e.elem->>'generation')::int
                   FROM jsonb_array_elements(r.policy_generations) WITH ORDINALITY AS e(elem, ord)
                  WHERE COALESCE((e.elem->>'abandoned')::boolean, false) = false
                  ORDER BY e.ord DESC LIMIT 1), 1),
       $2, 'expected', 'enforced', now()
  FROM agent_runs r
 WHERE r.id = $1 AND NOT EXISTS (SELECT 1 FROM run_proxy_starts WHERE run_id = $1)
ON CONFLICT (run_id, generation) DO NOTHING`, runID, jti); err != nil {
		t.Fatalf("approvaltest: record start of run %s: %v", runID, err)
	}
	return audit.WithPolicyToken(ctx, runID, jti)
}
