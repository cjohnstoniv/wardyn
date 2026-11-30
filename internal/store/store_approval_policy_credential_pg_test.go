// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the poll's close of a credential approval raised before stamps: no generation, digest
// or server key, so only the sandboxes' grant assignment says whose it is. Guarded by WARDYN_TEST_PG; skipped
// cleanly when unset.
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// seedCredentialGrantRow makes a grant on the run and a PENDING credential approval for it as a writer outside the
// store gate leaves it: its stamp columns hold the table's defaults, and its scope names no MCP server.
func seedCredentialGrantRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pg store.PG, runID uuid.UUID) (grant, approval uuid.UUID) {
	t.Helper()
	grant, approval = uuid.New(), uuid.New()
	if _, err := pg.CreateGrant(ctx, types.CredentialGrant{ID: grant, RunID: runID, CreatedAt: time.Now().UTC(),
		Spec: types.GrantSpec{Kind: types.GrantEnvSecret}}); err != nil {
		t.Fatalf("create grant: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state)
		VALUES ($1, $2, $3, 'credential', '{"lane":"env_secret"}', 'PENDING')`, approval, runID, grant); err != nil {
		t.Fatalf("seed credential approval: %v", err)
	}
	return grant, approval
}

func holdGrant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, key string, grant uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET grant_ids = ARRAY[$3]::uuid[] WHERE run_id = $1 AND server_key = $2`,
		runID, key, grant); err != nil {
		t.Fatalf("assign grant to %s: %v", key, err)
	}
}

// TestPG_UnstampedCredentialClosesForTheServerHoldingTheGrant: a credential row from before stamps names no
// server. The server whose sandbox holds its grant closes it, exactly once and durably; the run's proxy and
// another server see the row open and change nothing, whichever of the two sandboxes comes first.
func TestPG_UnstampedCredentialClosesForTheServerHoldingTheGrant(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	for _, holder := range []string{"files", "other"} { // the ordinal of the holder must not matter
		t.Run("held by "+holder, func(t *testing.T) {
			runID, files, other := legacyMCPRun(t, ctx, pool)
			owner, foreign := files, other
			if holder == "other" {
				owner, foreign = other, files
			}
			grant, id := seedCredentialGrantRow(t, ctx, pool, pg, runID)
			holdGrant(t, ctx, pool, runID, holder, grant)
			run := approvaltest.RaiseCtx(ctx, t, pool, runID)

			for name, raiser := range map[string]context.Context{"the run's proxy": run, "another server": foreign} {
				got, closed, err := pg.ReconcilePolicyStale(raiser, id, runID, types.ApprovalCredential)
				if err != nil || closed || got.State != types.ApprovalPending {
					t.Errorf("%s poll: %+v, closed=%v, %v; want the row left open", name, got, closed, err)
				}
			}
			if n := policyCloses(t, ctx, pool, id); n != 0 {
				t.Fatalf("closes by a raiser that does not hold the grant = %d, want 0", n)
			}
			got, closed, err := pg.ReconcilePolicyStale(owner, id, runID, types.ApprovalCredential)
			if err != nil || !closed || got.State != types.ApprovalCancelled || got.Reason != "policy_changed" || got.DecidedBy != "system" {
				t.Fatalf("owner poll: %+v, closed=%v, %v; want the row closed as policy_changed by the system", got, closed, err)
			}
			if _, closed, err := pg.ReconcilePolicyStale(owner, id, runID, types.ApprovalCredential); err != nil || closed {
				t.Fatalf("second poll: closed=%v, %v; want nothing left to close", closed, err)
			}
			if n := policyCloses(t, ctx, pool, id); n != 1 {
				t.Fatalf("closes = %d, want 1", n)
			}
		})
	}
}

// TestPG_UnstampedCredentialOfNoSandboxClosesForTheRunsProxy: a grant no sandbox holds is the run's proxy's. It
// closes the row; an MCP server, which does not hold the grant, cannot.
func TestPG_UnstampedCredentialOfNoSandboxClosesForTheRunsProxy(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, files, other := legacyMCPRun(t, ctx, pool)
	_, id := seedCredentialGrantRow(t, ctx, pool, pg, runID)
	for name, raiser := range map[string]context.Context{"files": files, "other": other} {
		if got, closed, err := pg.ReconcilePolicyStale(raiser, id, runID, types.ApprovalCredential); err != nil || closed ||
			got.State != types.ApprovalPending {
			t.Errorf("%s poll: %+v, closed=%v, %v; want the row left open", name, got, closed, err)
		}
	}
	got, closed, err := pg.ReconcilePolicyStale(approvaltest.RaiseCtx(ctx, t, pool, runID), id, runID, types.ApprovalCredential)
	if err != nil || !closed || got.State != types.ApprovalCancelled {
		t.Fatalf("the run's proxy poll: %+v, closed=%v, %v; want the row closed", got, closed, err)
	}
	if n := policyCloses(t, ctx, pool, id); n != 1 {
		t.Fatalf("closes = %d, want 1", n)
	}
}

// TestPG_StampedCredentialKeepsItsStampedSubject: a credential row that carries a server key in its stamp is that
// server's whatever the sandboxes hold; the grant assignment applies to unstamped rows only.
func TestPG_StampedCredentialKeepsItsStampedSubject(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, files, other := legacyMCPRun(t, ctx, pool)
	grant, id := seedCredentialGrantRow(t, ctx, pool, pg, runID)
	holdGrant(t, ctx, pool, runID, "other", grant) // the assignment names "other"; the stamp names "files"
	if _, err := pool.Exec(ctx, `UPDATE approvals SET policy_digest = 'old', policy_mcp_server = 'files' WHERE id = $1`, id); err != nil {
		t.Fatalf("stamp: %v", err)
	}
	if got, closed, err := pg.ReconcilePolicyStale(other, id, runID, types.ApprovalCredential); err != nil || closed ||
		got.State != types.ApprovalPending {
		t.Fatalf("the assigned server's poll: %+v, closed=%v, %v; want the stamp's subject to rule", got, closed, err)
	}
	if _, closed, err := pg.ReconcilePolicyStale(files, id, runID, types.ApprovalCredential); err != nil || !closed {
		t.Fatalf("the stamped server's poll: closed=%v, %v; want closed", closed, err)
	}
	if n := policyCloses(t, ctx, pool, id); n != 1 {
		t.Fatalf("closes = %d, want 1", n)
	}
}
