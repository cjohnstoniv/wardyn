// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run read right after its pause answered, against store.PG. Guarded by WARDYN_TEST_PG: skipped cleanly when unset,
// must PASS when set.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A paused run is stored RUNNING and read PAUSED, and the pause is paused_at and paused_reason: GET /runs/{id} shows
// all three as soon as the stop pause has answered, because the stopped mark is written ahead of the agent's stop and
// its answer.
func TestPG_PausedRunReadShowsThePauseAtOnce(t *testing.T) {
	rn := &pgStopRunner{pauseRunner: &pauseRunner{fakeRunner: &fakeRunner{}, freeze: map[types.ConfinementClass]bool{types.CC1: true}}}
	srv, pool := pgHarnessWithRunner(t, rn)
	srv.cfg.Broker = pgEpochBroker{srv.cfg.Broker.(*fakeBroker)}
	pg := store.NewPG(pool)
	ctx := context.Background()
	run := newFinalizeRun()
	run.SandboxRef, run.Interactive = "ref-pause-read-"+run.ID.String(), true
	created, err := pg.CreateRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='RUNNING', sandbox_ref=$2 WHERE id=$1`, created.ID, run.SandboxRef); err != nil {
		t.Fatal(err)
	}
	cur, _ := pg.GetRun(ctx, created.ID)
	if _, err := srv.pauseStop(ctx, cur, types.ActorSystem, "wardynd", string(types.PauseManual)); err != nil {
		t.Fatalf("pauseStop: %v", err)
	}

	w := do(t, srv, http.MethodGet, "/api/v1/runs/"+created.ID.String(), adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET run = %d %s, want 200", w.Code, w.Body.String())
	}
	// The plain list takes the store's page read, a path no in-memory fixture reaches.
	lw := do(t, srv, http.MethodGet, "/api/v1/runs", adminToken, "")
	if lw.Code != http.StatusOK {
		t.Fatalf("GET runs = %d %s, want 200", lw.Code, lw.Body.String())
	}
	var listed []struct {
		ID    uuid.UUID      `json:"id"`
		State types.RunState `json:"state"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, r := range listed {
		if r.ID == created.ID {
			seen = true
			if r.State != types.RunPaused {
				t.Errorf("GET /runs reads the paused run as %s, want PAUSED", r.State)
			}
		}
	}
	if !seen {
		t.Errorf("GET /runs did not list run %s among %d runs", created.ID, len(listed))
	}
	var got struct {
		State        types.RunState    `json:"state"`
		PausedAt     *string           `json:"paused_at"`
		PausedReason types.PauseReason `json:"paused_reason"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != types.RunPaused || got.PausedAt == nil || got.PausedReason != types.PauseStopped {
		t.Fatalf("GET right after the pause = state %s paused_at %v paused_reason %q; want PAUSED, set, %q", got.State, got.PausedAt, got.PausedReason, types.PauseStopped)
	}
}
