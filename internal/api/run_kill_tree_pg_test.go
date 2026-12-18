// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The kill of a run against the insert of its child, on a real Postgres. Guarded by WARDYN_TEST_PG: skipped cleanly
// when unset, must PASS when set.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A kill and a child's insert run together: the insert either lands before the kill's claim, and the kill finds the
// child, or the claim has won and the insert is refused. Every child that was stored is KILLED once the kill returns.
func TestKillRacesChildInsert(t *testing.T) {
	pg := store.NewPG(throwawayPGPool(t))
	h := newHarness(t)
	srv := New(baseTestConfig(h, pg))
	ctx := context.Background()
	for i := range 50 {
		now := time.Now().UTC()
		row := func() types.AgentRun {
			return types.AgentRun{ID: uuid.New(), State: types.RunRunning, CreatedBy: "sub-owner", Agent: "claude-code",
				ConfinementClass: types.CC2, RunnerTarget: "docker", CreatedAt: now, UpdatedAt: now}
		}
		parent, err := pg.CreateRun(ctx, row())
		if err != nil {
			t.Fatalf("round %d: create the parent: %v", i, err)
		}
		child := row()
		(&childRunCreate{parent: parent}).stamp(&child)
		var wg sync.WaitGroup
		var killErr, insertErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, killErr = srv.killRunCascade(ctx, parent, types.ActorSystem, "wardynd", nil)
		}()
		go func() {
			defer wg.Done()
			_, insertErr = pg.CreateRun(ctx, child)
		}()
		wg.Wait()
		if killErr != nil {
			t.Fatalf("round %d: kill: %v", i, killErr)
		}
		if insertErr != nil {
			if !errors.Is(insertErr, store.ErrRunParentEnded) {
				t.Fatalf("round %d: insert: %v", i, insertErr)
			}
			continue
		}
		got, err := pg.GetRun(ctx, child.ID)
		if err != nil || got.State != types.RunKilled {
			t.Fatalf("round %d: the stored child is %q (%v), want KILLED", i, got.State, err)
		}
	}
}
