// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the close of a run's stale approvals once its new policy generation is enforced
// (ClosePolicyStaleForRun, through approval.ClosePolicyStaleForRun so each close's approval.cancel row is counted).
// Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingApprovalStore is the approval FSM's store over PG that keeps the audit rows the FSM writes.
type recordingApprovalStore struct {
	store.PG
	mu     sync.Mutex
	events []types.AuditEvent
}

func (r *recordingApprovalStore) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

// cancelsOf is how many approval.cancel rows st recorded for approval id.
func (r *recordingApprovalStore) cancelsOf(id uuid.UUID) int {
	n := 0
	for _, ev := range r.events {
		if ev.Action == "approval.cancel" && ev.Target == id.String() {
			n++
		}
	}
	return n
}

// apInsertRow inserts a PENDING row of runID with kind, scope and stamp straight into the table, as a writer that
// stamps as given would.
func apInsertRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, kind types.ApprovalKind, scope string, gen int, digest, mcp string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO approvals (id, run_id, kind, requested_scope, state, policy_generation, policy_digest,
		policy_mcp_server) VALUES ($1, $2, $3, $4::jsonb, 'PENDING', $5, $6, $7)`, id, runID, string(kind), scope, gen, digest, mcp); err != nil {
		t.Fatalf("insert %s row: %v", kind, err)
	}
	return id
}

// TestPG_ClosePolicyStaleForRun: once generation 2 is enforced, the run's (1, d1) row and its unstamped run row close
// with one approval.cancel row each, as a decision on them would. The current (2, d2) row, an MCP server's rows, an
// exempt row and another run's stale row stay open. Asked again, nothing more closes.
func TestPG_ClosePolicyStaleForRun(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	st := &recordingApprovalStore{PG: pg}
	runID, raise := apInPlaceRun(t, ctx, pool)
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	stale := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "stale.example.com")
	mcpRow := apMustCreate(t, apMCP(ctx, runID, "srvA", "jti-a"), pg, runID, types.ApprovalToolCall, "server.example.com")
	legacy := apR1Insert(t, ctx, pool, runID, types.ApprovalEgressDomain)
	legacyMCP := apInsertRow(t, ctx, pool, runID, types.ApprovalEgressDomain, `{"host":"files.example.com","mcp_sandbox":"files"}`, 0, "", "")
	exempt := apR1Insert(t, ctx, pool, runID, types.ApprovalHumanTakeover)
	other, otherRaise := apInPlaceRun(t, ctx, pool)
	otherStale := apMustCreate(t, otherRaise, pg, other, types.ApprovalEgressDomain, "other.example.com")
	apEditInPlace(t, ctx, pool, other) // the other run's row is stale too, but nothing asks for that run
	apEditInPlace(t, ctx, pool, runID)
	current := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "current.example.com")

	n, err := approval.ClosePolicyStaleForRun(ctx, st, runID, 2)
	if err != nil || n != 2 {
		t.Fatalf("close = %d, %v; want the stale and the unstamped run rows", n, err)
	}
	for name, id := range map[string]uuid.UUID{"(1, d1) row": stale.ID, "unstamped run row": legacy} {
		if got := apRead(t, ctx, pg, id); got.State != types.ApprovalCancelled || got.DecidedBy != "system" || got.Reason != "policy_changed" {
			t.Errorf("%s: %s by %q (%s); want CANCELLED by system, policy_changed", name, got.State, got.DecidedBy, got.Reason)
		}
		if c := st.cancelsOf(id); c != 1 {
			t.Errorf("%s: %d approval.cancel rows, want 1", name, c)
		}
	}
	open := map[string]uuid.UUID{"(2, d2) row": current.ID, "MCP row": mcpRow.ID, "unstamped MCP hold": legacyMCP,
		"exempt row": exempt, "another run's stale row": otherStale.ID}
	for name, id := range open {
		if got := apRead(t, ctx, pg, id); got.State != types.ApprovalPending || st.cancelsOf(id) != 0 {
			t.Errorf("%s: %s with %d cancel rows; want PENDING and none", name, got.State, st.cancelsOf(id))
		}
	}
	if n, err := approval.ClosePolicyStaleForRun(ctx, st, runID, 2); err != nil || n != 0 {
		t.Errorf("asked again: %d, %v; want nothing more", n, err)
	}
	if len(st.events) != 2 {
		t.Errorf("audit rows = %d, want 2", len(st.events))
	}
}

// TestPG_ClosePolicyStaleForRunWaitsForTheEnforcedGeneration: nothing closes while the generation asked for is not
// the run's current one, or its start is not enforced, since an abandon could still make the row current again.
func TestPG_ClosePolicyStaleForRunWaitsForTheEnforcedGeneration(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	st := &recordingApprovalStore{PG: pg}
	scope, _ := json.Marshal(map[string]string{"host": "held.example.com"})

	pending := apRun(t, ctx, pool, apGens("1", "2:T2"), "T2", "1:enforced", "2:pending")
	held := apInsertRow(t, ctx, pool, pending, types.ApprovalEgressDomain, string(scope), 1, "d1", "")
	if n, err := approval.ClosePolicyStaleForRun(ctx, st, pending, 2); err != nil || n != 0 {
		t.Errorf("start pending: %d, %v; want nothing closed", n, err)
	}
	if n, err := approval.ClosePolicyStaleForRun(ctx, st, pending, 1); err != nil || n != 0 {
		t.Errorf("generation 1 is not current: %d, %v; want nothing closed", n, err)
	}
	if got := apRead(t, ctx, pg, held); got.State != types.ApprovalPending {
		t.Errorf("the (1, d1) row: %s, want PENDING", got.State)
	}
	if err := pg.AbandonRunPolicyGeneration(ctx, pending, 2, nil); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if got := apRead(t, ctx, pg, held); got.State != types.ApprovalPending || got.PolicyChanged {
		t.Errorf("after the abandon: %s, policy_changed=%v; want PENDING and current again", got.State, got.PolicyChanged)
	}
	if len(st.events) != 0 {
		t.Errorf("audit rows = %d, want none", len(st.events))
	}
}
