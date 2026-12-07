// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestWireRunState: PAUSED is read for a RUNNING run with paused_at for every pause reason; a lost run, a run with
// no pause and an ended run with a stale paused_at read as stored.
func TestWireRunState(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		run  types.AgentRun
		want types.RunState
	}{
		{"waiting", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseWaiting}, types.RunPaused},
		{"idle", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseIdle}, types.RunPaused},
		{"manual", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseManual}, types.RunPaused},
		{"stopped", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseStopped}, types.RunPaused},
		{"resuming", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseResuming}, types.RunPaused},
		{"lost", types.AgentRun{State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseStopped, LostAt: &now, LostReason: types.LostReboot}, types.RunRunning},
		{"not paused", types.AgentRun{State: types.RunRunning}, types.RunRunning},
		{"stopped run with a stale pause", types.AgentRun{State: types.RunStopped, PausedAt: &now, PausedReason: types.PauseStopped}, types.RunStopped},
	} {
		if got := wireRunState(tc.run); got != tc.want {
			t.Errorf("%s: wireRunState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRunReadsAnswerPaused: once a run's pause is stored, GET /runs/{id} and every form of GET /runs answer PAUSED
// for it, while the store still holds RUNNING.
func TestRunReadsAnswerPaused(t *testing.T) {
	srv, ast, aap := meAttentionFixture(t)
	id := uuid.New()
	now := time.Now().UTC()
	ast.mu.Lock()
	ast.runs[id] = types.AgentRun{ID: id, CreatedBy: "sub-member", State: types.RunRunning, PausedAt: &now, PausedReason: types.PauseStopped}
	ast.mu.Unlock()

	if w := do(t, srv, http.MethodGet, "/api/v1/runs/"+id.String(), adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("GET run = %d %s", w.Code, w.Body.String())
	} else {
		var got types.AgentRun
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.State != types.RunPaused || got.PausedAt == nil || got.PausedReason != types.PauseStopped {
			t.Errorf("GET run = state %q paused_at %v reason %q, want PAUSED with the pause", got.State, got.PausedAt, got.PausedReason)
		}
	}
	for _, path := range []string{"/api/v1/runs", "/api/v1/runs?limit=10&offset=0", "/api/v1/runs?status=active"} {
		runs := decodeRuns(t, do(t, srv, http.MethodGet, path, adminToken, ""))
		if len(runs) != 1 || runs[0].State != types.RunPaused {
			t.Errorf("GET %s = %d runs, first state %q, want one PAUSED run", path, len(runs), firstState(runs))
		}
	}
	// A member's own list takes the creator-scoped read.
	member := ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
	if runs := decodeRuns(t, doSSO(t, srv, http.MethodGet, "/api/v1/runs", member, "")); len(runs) != 1 || runs[0].State != types.RunPaused {
		t.Errorf("a member's GET /runs = %d runs, first state %q, want one PAUSED run", len(runs), firstState(runs))
	}
	// status=needs reads the live set, projects attention, then windows it: a paused run held on an approval
	// its owner can decide is in it, and reads PAUSED.
	aap.mu.Lock()
	aap.byID[uuid.UUID{14: 1}] = pendingRow(id, types.ApprovalEgressDomain, `{"host":"h1","mode":"wait_for_review"}`, nil)
	aap.mu.Unlock()
	if runs := decodeRuns(t, doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&status=needs", member, "")); len(runs) != 1 || runs[0].State != types.RunPaused {
		t.Errorf("GET /runs?status=needs = %d runs, first state %q, want one PAUSED run", len(runs), firstState(runs))
	}

	stored, err := ast.GetRun(context.Background(), id)
	if err != nil || stored.State != types.RunRunning {
		t.Errorf("the store reads state %q (err %v), want RUNNING: PAUSED is never stored", stored.State, err)
	}
}

func firstState(runs []types.AgentRun) types.RunState {
	if len(runs) == 0 {
		return ""
	}
	return runs[0].State
}
