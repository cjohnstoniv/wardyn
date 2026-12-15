// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sweepReadStore is the PG store that counts how often the sweep is handed each session.
type sweepReadStore struct {
	PG    store.PG
	mu    sync.Mutex
	reads map[uuid.UUID]int
}

func (s *sweepReadStore) AssistantSessionsToSweep(ctx context.Context, before time.Time, after store.AssistantSweepCursor, limit int) ([]types.AssistantSession, error) {
	due, err := s.PG.AssistantSessionsToSweep(ctx, before, after, limit)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range due {
		s.reads[d.ID]++
	}
	return due, err
}

// A full page of expired sessions that another transaction holds locked does not stop the sweep: in the same pass
// the expired session behind them is cleaned, each locked one is read once, and they are left for the next sweep.
// Guarded by WARDYN_TEST_PG.
func TestPG_AssistantSweepPassesALockedPageConcurrently(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	st := &sweepReadStore{PG: store.NewPG(pool), reads: map[uuid.UUID]int{}}
	ended := func(age time.Duration) uuid.UUID {
		person := "sweep-" + uuid.NewString()
		s, err := st.PG.CreateAssistantSession(ctx, types.AssistantSession{ID: uuid.New(), Principal: person, Email: person + "@example.com",
			Role: "user", Purpose: types.AssistantCompose, TargetKind: types.AssistantTargetTemplate,
			Binding: types.AssistantBinding{ProviderID: "p", ProviderUID: "uid-1", Model: "m"}, State: types.AssistantSessionFetching})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PG.AppendAssistantEvent(ctx, s.ID, types.AssistantEventUserMessage, []byte(`{"turn":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.PG.EndAssistantSession(ctx, s.ID, types.AssistantEndPerson); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE assistant_sessions SET ended_at = $2 WHERE id = $1`, s.ID, time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	locked := make([]uuid.UUID, assistantSweepBatch)
	for i := range locked {
		locked[i] = ended(200*time.Hour + time.Duration(i)*time.Minute)
	}
	behind := ended(100 * time.Hour)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, `SELECT id FROM assistant_sessions WHERE id = ANY($1) FOR UPDATE`, locked); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t)
	cfg := baseTestConfig(h, overPG(st))
	cfg.RunOutputRetention = 72 * time.Hour
	srv := New(cfg)
	done := make(chan error, 1)
	go func() { done <- srv.sweepAssistantSessions(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the sweep did not finish its pass past the locked page")
	}
	// The pass is over, so the lock is let go before this goroutine reads the pool again: one goroutine holding a
	// connection while it asks for another is the nested acquire the pool guard refuses.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	var behindEvents, lockedEvents int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM assistant_session_events WHERE session_id = $1`, behind).Scan(&behindEvents); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM assistant_session_events WHERE session_id = ANY($1)`, locked).Scan(&lockedEvents); err != nil {
		t.Fatal(err)
	}
	if behindEvents != 0 || lockedEvents != len(locked) {
		t.Errorf("after the pass the session behind keeps %d events and the locked ones %d, want 0 and %d", behindEvents, lockedEvents, len(locked))
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, id := range locked {
		if n := st.reads[id]; n != 1 {
			t.Errorf("locked session %s was read %d times in the pass, want once", id, n)
		}
	}
}
