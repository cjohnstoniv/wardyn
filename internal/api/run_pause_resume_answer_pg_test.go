// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// What Resume answers for a frozen run against store.PG. Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS
// when set.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pauseLandsAfterClear is the PG store whose first successful ClearRunPaused is followed, at once, by a person's
// pause: the pause that lands after a Resume's thaw has cleared the row.
type pauseLandsAfterClear struct {
	PG    store.PG
	pool  *pgxpool.Pool
	armed atomic.Bool
}

func (s *pauseLandsAfterClear) ClearRunPaused(ctx context.Context, id uuid.UUID) (bool, error) {
	cleared, err := s.PG.ClearRunPaused(ctx, id)
	if err == nil && cleared && s.armed.CompareAndSwap(true, false) {
		_, err = s.pool.Exec(ctx, `UPDATE agent_runs SET paused_at = now(), paused_reason = $2 WHERE id = $1`, id, string(types.PauseManual))
	}
	return cleared, err
}

// TestPG_ResumeFrozen_AnswersTheRunsPausedFlagAfterTheThaw: Resume of a frozen run answers the paused flag the row
// reads after the thaw, not a constant false. A pause that lands once the thaw has cleared the row is answered as
// paused; a Resume with nothing landing after it answers not paused.
func TestPG_ResumeFrozen_AnswersTheRunsPausedFlagAfterTheThaw(t *testing.T) {
	rn := &pgStopRunner{pauseRunner: &pauseRunner{fakeRunner: &fakeRunner{}, freeze: map[types.ConfinementClass]bool{types.CC1: true}}}
	srv, pool := pgHarnessWithRunner(t, rn)
	pg := store.NewPG(pool)
	hook := &pauseLandsAfterClear{PG: pg, pool: pool}
	srv.cfg.Store = overPG(hook)
	ctx := context.Background()
	run := newFinalizeRun()
	run.SandboxRef = "ref-resume-answer-" + run.ID.String()
	created, err := pg.CreateRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='RUNNING', sandbox_ref=$2 WHERE id=$1`, created.ID, run.SandboxRef); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/runs/" + created.ID.String()
	answer := func(step string) bool {
		t.Helper()
		w := do(t, srv, http.MethodPost, path+"/resume", adminToken, "")
		var got struct {
			Paused bool `json:"paused"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || !strings.Contains(w.Body.String(), `"paused"`) {
			t.Fatalf("%s: resume = %d %s, want 200 with a paused flag", step, w.Code, w.Body.String())
		}
		return got.Paused
	}

	if w := do(t, srv, http.MethodPost, path+"/pause", adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("pause = %d %s, want 200", w.Code, w.Body.String())
	}
	hook.armed.Store(true)
	if !answer("a pause lands after the thaw") {
		t.Error("a pause landed after the thaw, and Resume answered paused:false")
	}
	if got, _ := pg.GetRun(ctx, created.ID); got.PausedAt == nil {
		t.Fatal("the pause that landed after the thaw is not on the row")
	}
	if answer("nothing lands after the thaw") {
		t.Error("a Resume with no pause after it answered paused:true")
	}
	if got, _ := pg.GetRun(ctx, created.ID); got.PausedAt != nil {
		t.Errorf("after the second resume: paused at %v", got.PausedAt)
	}
}
