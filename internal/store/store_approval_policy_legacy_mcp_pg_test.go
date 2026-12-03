// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the approval policy close on rows the stamp alone does not place: an MCP server's
// egress hold raised before stamps (no stamp, the server's label in its scope), a server whose sandbox rows
// disagree on the digest, and a run whose scalar digest differs from its recorded generation's. Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// legacyMCPRun is a running run whose scalar policy digest is run-digest, with one ready sandbox row for server
// "files" (digest m1, token jti-files) and one for "other" (digest m9, token jti-other). It returns the contexts
// the two servers' proxies raise under, as the MCP door builds them: the run token, then the server key.
func legacyMCPRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (runID uuid.UUID, files, other context.Context) {
	t.Helper()
	r := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'run-digest' WHERE id = $1`, r.ID); err != nil {
		t.Fatalf("set run digest: %v", err)
	}
	seedSandbox(t, ctx, pool, r.ID, 0, "files", "m1", "jti-files")
	seedSandbox(t, ctx, pool, r.ID, 1, "other", "m9", "jti-other")
	mcp := func(key, jti string) context.Context {
		return audit.WithMCPSandbox(audit.WithPolicyToken(ctx, r.ID, jti), key)
	}
	return r.ID, mcp("files", "jti-files"), mcp("other", "jti-other")
}

func seedSandbox(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, ordinal int, key, digest, jti string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO run_mcp_sandboxes (run_id, ordinal, server_key, state, policy_digest, cp_token_jti)
		VALUES ($1, $2, $3, 'ready', $4, $5)`, runID, ordinal, key, digest, jti); err != nil {
		t.Fatalf("seed sandbox %s/%d: %v", key, ordinal, err)
	}
}

// seedHold inserts a PENDING egress hold of key's server as a writer outside the store gate leaves it: with
// generation 0 and the given digest and stamp key. An empty digest and stampKey is a row from before stamps.
func seedHold(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, key, digest, stampKey string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	scope := fmt.Sprintf(`{"host":"%s.example.com","mode":"wait_for_review","mcp_sandbox":%q}`, id, key)
	if _, err := pool.Exec(ctx, `INSERT INTO approvals (id, run_id, kind, requested_scope, state, policy_digest, policy_mcp_server)
		VALUES ($1, $2, 'egress_domain', $3, 'PENDING', $4, $5)`, id, runID, scope, digest, stampKey); err != nil {
		t.Fatalf("seed hold: %v", err)
	}
	return id
}

// policyCloses counts the policy_changed closes of approval id: one close is one cancel.
func policyCloses(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE id = $1 AND state = 'CANCELLED'
		AND decided_by = 'system' AND reason = 'policy_changed'`, id).Scan(&n); err != nil {
		t.Fatalf("count closes: %v", err)
	}
	return n
}

func asPolicyChanged(t *testing.T, err error) *types.ApprovalPolicyChangedError {
	t.Helper()
	var refusal *types.ApprovalPolicyChangedError
	if !errors.Is(err, types.ErrApprovalPolicyChanged) || !errors.As(err, &refusal) {
		t.Fatalf("err = %v; want a *types.ApprovalPolicyChangedError", err)
	}
	return refusal
}

// TestPG_LegacyMCPHoldClosesForItsServer: an unstamped hold labelled "files" is that server's. Its own proxy's
// poll and rejoin close it, and so does a person's decision, which reports the server's digest, not the run's
// policy. Each closes it exactly once.
func TestPG_LegacyMCPHoldClosesForItsServer(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, files, _ := legacyMCPRun(t, ctx, pool)

	t.Run("poll", func(t *testing.T) {
		id := seedHold(t, ctx, pool, runID, "files", "", "")
		if got, err := pg.GetApproval(ctx, id); err != nil || !got.PolicyChanged {
			t.Fatalf("read: %+v, %v; want policy_changed on an unstamped row", got, err)
		}
		got, closed, err := pg.ReconcilePolicyStale(files, id, runID, types.ApprovalEgressDomain)
		if err != nil || !closed || got.State != types.ApprovalCancelled || got.Reason != "policy_changed" {
			t.Fatalf("poll: %+v, closed=%v, %v; want the row closed as policy_changed", got, closed, err)
		}
		if _, closed, err := pg.ReconcilePolicyStale(files, id, runID, types.ApprovalEgressDomain); err != nil || closed {
			t.Fatalf("second poll: closed=%v, %v; want nothing left to close", closed, err)
		}
		if n := policyCloses(t, ctx, pool, id); n != 1 {
			t.Fatalf("closes = %d, want 1", n)
		}
	})
	t.Run("rejoin", func(t *testing.T) {
		id := seedHold(t, ctx, pool, runID, "files", "", "")
		got, ok, err := pg.StampApprovalRejoin(files, id, runID, types.ApprovalEgressDomain)
		refusal := asPolicyChanged(t, err)
		if ok || got.State != types.ApprovalCancelled || refusal.MCPServer != "files" || refusal.CurrentDigest != "m1" ||
			refusal.RaisedDigest != "" || refusal.RaisedGeneration != 0 {
			t.Fatalf("rejoin: %+v, ok=%v, %+v; want the row closed with the server's digest", got, ok, refusal)
		}
		if _, ok, err := pg.StampApprovalRejoin(files, id, runID, types.ApprovalEgressDomain); err != nil || ok {
			t.Fatalf("second rejoin: ok=%v, %v; want not joined and no error", ok, err)
		}
		if n := policyCloses(t, ctx, pool, id); n != 1 {
			t.Fatalf("closes = %d, want 1", n)
		}
	})
	t.Run("person decides", func(t *testing.T) {
		id := seedHold(t, ctx, pool, runID, "files", "", "")
		decision := types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "u"}
		got, err := pg.DecideApproval(ctx, id, decision)
		refusal := asPolicyChanged(t, err)
		if got.State != types.ApprovalCancelled || refusal.MCPServer != "files" || refusal.CurrentDigest != "m1" ||
			refusal.CurrentGeneration != 0 {
			t.Fatalf("decide: %+v, %+v; want the server's digest as evidence, not run-digest", got, refusal)
		}
		if _, err := pg.DecideApproval(ctx, id, decision); !errors.Is(err, store.ErrAlreadyDecided) {
			t.Fatalf("second decide: %v; want ErrAlreadyDecided", err)
		}
		if n := policyCloses(t, ctx, pool, id); n != 1 {
			t.Fatalf("closes = %d, want 1", n)
		}
	})
}

// TestPG_LegacyMCPHoldRefusesAnotherSubject: another server's proxy and the run's own proxy neither close nor join
// a hold labelled "files"; it stays PENDING until its own server closes it, once.
func TestPG_LegacyMCPHoldRefusesAnotherSubject(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, files, other := legacyMCPRun(t, ctx, pool)
	run := approvaltest.RaiseCtx(ctx, t, pool, runID)
	id := seedHold(t, ctx, pool, runID, "files", "", "")
	for name, raiser := range map[string]context.Context{"another server": other, "the run's proxy": run} {
		if got, closed, err := pg.ReconcilePolicyStale(raiser, id, runID, types.ApprovalEgressDomain); err != nil || closed ||
			got.State != types.ApprovalPending {
			t.Errorf("%s poll: %+v, closed=%v, %v; want the row left open", name, got, closed, err)
		}
		if _, ok, err := pg.StampApprovalRejoin(raiser, id, runID, types.ApprovalEgressDomain); err != nil || ok {
			t.Errorf("%s rejoin: ok=%v, %v; want not joined and no error", name, ok, err)
		}
	}
	if n := policyCloses(t, ctx, pool, id); n != 0 {
		t.Fatalf("closes by another subject = %d, want 0", n)
	}
	if _, closed, err := pg.ReconcilePolicyStale(files, id, runID, types.ApprovalEgressDomain); err != nil || !closed {
		t.Fatalf("own server's poll: closed=%v, %v; want closed", closed, err)
	}
	if n := policyCloses(t, ctx, pool, id); n != 1 {
		t.Fatalf("closes = %d, want 1", n)
	}
}

// TestPG_MCPRefusalSplitDigestIsUnknown: when a server's sandbox rows disagree on the digest, no row's digest is
// the server's policy. The raise is refused, and a refused decision reports the current digest as unknown, never
// the first row's (here equal to the raised one).
func TestPG_MCPRefusalSplitDigestIsUnknown(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, files, _ := legacyMCPRun(t, ctx, pool)
	seedSandbox(t, ctx, pool, runID, 2, "files", "m2", "jti-files")
	if _, err := pg.ApprovalPolicyStamp(files, runID, types.ApprovalEgressDomain); !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("raise on split digests: %v; want ErrApprovalPolicyUnknown", err)
	}
	id := seedHold(t, ctx, pool, runID, "files", "m1", "files")
	got, err := pg.DecideApproval(ctx, id, types.ApprovalDecision{State: types.ApprovalDenied, DecidedBy: "u"})
	refusal := asPolicyChanged(t, err)
	if got.State != types.ApprovalCancelled || refusal.MCPServer != "files" || refusal.RaisedDigest != "m1" || refusal.CurrentDigest != "" {
		t.Fatalf("decide: %+v, %+v; want closed with the current digest unknown", got, refusal)
	}
	if n := policyCloses(t, ctx, pool, id); n != 1 {
		t.Fatalf("closes = %d, want 1", n)
	}
}

// TestPG_RunStampDigestIsTheGenerationsOwn: the run's scalar digest and its recorded current generation's digest
// differ. The raise stamps, and a refused decision reports, the generation's own digest
// (RunPolicyState.Stamp(false, "")), never the scalar.
func TestPG_RunStampDigestIsTheGenerationsOwn(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	r := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'scalar-2', token_jti = 'tok-2',
		policy_generations = '[{"generation":1,"digest":"d1","token_ids":["tok-1"]},{"generation":2,"digest":"d2","token_ids":["tok-2"]}]'
		WHERE id = $1`, r.ID); err != nil {
		t.Fatalf("seed generations: %v", err)
	}
	raise := approvaltest.RaiseCtx(ctx, t, pool, r.ID)
	want := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	if got, err := pg.ApprovalPolicyStamp(raise, r.ID, types.ApprovalEgressDomain); err != nil || got != want {
		t.Fatalf("stamp: %+v, %v; want %+v", got, err, want)
	}
	created, err := pg.CreateApproval(raise, types.ApprovalRequest{ID: uuid.New(), RunID: r.ID, Kind: types.ApprovalEgressDomain,
		State: types.ApprovalPending, RequestedScope: []byte(`{"host":"pkg.example.com","mode":"wait_for_review"}`)})
	if err != nil || created.PolicyGeneration != 2 || created.PolicyDigest != "d2" || created.PolicyChanged {
		t.Fatalf("create: %+v, %v; want stamped (2, d2) and current", created, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'scalar-3',
		policy_generations = policy_generations || '[{"generation":3,"digest":"d3","token_ids":["tok-3"]}]'::jsonb
		WHERE id = $1`, r.ID); err != nil {
		t.Fatalf("advance: %v", err)
	}
	got, err := pg.DecideApproval(ctx, created.ID, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "u"})
	refusal := asPolicyChanged(t, err)
	if got.State != types.ApprovalCancelled || refusal.RaisedGeneration != 2 || refusal.RaisedDigest != "d2" ||
		refusal.CurrentGeneration != 3 || refusal.CurrentDigest != "d3" || refusal.MCPServer != "" {
		t.Fatalf("decide: %+v, %+v; want (2, d2) raised and (3, d3) current", got, refusal)
	}
	if n := policyCloses(t, ctx, pool, created.ID); n != 1 {
		t.Fatalf("closes = %d, want 1", n)
	}
}
