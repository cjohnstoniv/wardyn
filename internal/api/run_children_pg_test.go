// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A child run's insert on a real Postgres. Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The parent is killed after the handler's checks and before the insert: the insert's own read of the ancestors sees it
// ended, so the child is never stored, and the answer is the parent-ended refusal.
func TestChildRunInsertRefusedAfterParentKilled(t *testing.T) {
	pg := store.NewPG(throwawayPGPool(t))
	ctx := context.Background()
	now := time.Now().UTC()
	parent, err := pg.CreateRun(ctx, types.AgentRun{ID: uuid.New(), State: types.RunRunning, CreatedBy: "sub-owner", Agent: "claude-code",
		ConfinementClass: types.CC2, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create the parent: %v", err)
	}
	if _, err := pg.Pool.Exec(ctx, `UPDATE agent_runs SET state = 'KILLED' WHERE id = $1`, parent.ID); err != nil {
		t.Fatal(err)
	}
	child := types.AgentRun{ID: uuid.New(), State: types.RunPending, CreatedBy: "sub-owner", Agent: "claude-code", ConfinementClass: types.CC2,
		CreatedAt: now, UpdatedAt: now}
	(&childRunCreate{parent: parent}).stamp(&child)
	if _, err := pg.CreateRun(ctx, child); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("the insert of a child of a killed parent = %v, want ErrRunParentEnded", err)
	}
	if _, err := pg.GetRun(ctx, child.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the refused child was stored: %v", err)
	}
	// The create answers it as a refusal that settles the identity it minted, not as a 500.
	h := newHarness(t)
	srv := New(baseTestConfig(h, pg))
	token := h.mintRunToken(t, child.ID)
	w := httptest.NewRecorder()
	srv.refuseCreatedRun(w, httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil), child.ID, types.ResolvedRunnerPool{}, store.ErrRunParentEnded)
	if w.Code != http.StatusConflict || childReason(t, w) != reasonChildRunParentEnded {
		t.Errorf("refusal = %d %s, want 409 %s", w.Code, w.Body.String(), reasonChildRunParentEnded)
	}
	if _, err := h.idp.Verify(ctx, token, internalAudience); err == nil {
		t.Error("the identity minted for the refused child still verifies")
	}
}
