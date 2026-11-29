// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lockDecidersBoundaryBody is a boundary write that newly locks the deciders knob.
const lockDecidersBoundaryBody = `{"mode":"hard_limits","spec":{},"limits":{},"locked_knobs":["deciders"]}`

// storedBoundaryLocksDeciders is whether the stored boundary binds the deciders knob.
func (e *unitAdminEnv) storedBoundaryLocksDeciders() bool {
	e.t.Helper()
	b, err := store.GetBoundaryQ(context.Background(), e.pool)
	if err != nil {
		e.t.Fatalf("read the boundary: %v", err)
	}
	return b.HardLimits() && slices.Contains(b.LockedKnobs, types.DeciderLockKnob)
}

// advisoryWaiters is how many sessions of this database wait for an advisory lock, read on tx: the caller
// holds tx's connection, and a second one from the pool is the nested acquire the pool guard stops. pg_locks
// is live on every read, so the poll sees new waiters inside the one transaction.
func (e *unitAdminEnv) advisoryWaiters(tx pgx.Tx) int {
	e.t.Helper()
	var n int
	err := tx.QueryRow(context.Background(), `
		SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND NOT granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n)
	if err != nil {
		e.t.Fatalf("read pg_locks: %v", err)
	}
	return n
}

// TestPG_BoundaryDecidersLockConcurrentWithUnitDeciders: a boundary write that newly locks the deciders knob
// and a unit's deciders write cannot both commit. The test holds the governance graph lock in its own
// transaction with a unit's rules written and uncommitted, as a deciders write does, then sends the boundary
// write. It must wait for the lock, and once the rules commit it is refused unit_knob_locked: exactly one of the
// two writes is stored. A boundary write that returned while the lock was held did not take it.
func TestPG_BoundaryDecidersLockConcurrentWithUnitDeciders(t *testing.T) {
	const boundaryPath = "/api/v1/governance/boundary"
	// race starts send in a goroutine while the test holds the graph lock with a unit's rules written, and
	// returns the answer once the rules are committed.
	race := func(t *testing.T, e *unitAdminEnv, send func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		ctx := context.Background()
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.LockGovernanceGraph(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetUnitDecidersQ(ctx, tx, e.a1.ID, []types.DeciderRule{{Kinds: []string{"egress_domain"}, Who: []string{"owner"}, MaxScope: "run"}}, "race"); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- send() }()
		deadline := time.Now().Add(10 * time.Second)
		for e.advisoryWaiters(tx) < 1 {
			select {
			case w := <-done:
				t.Fatalf("the boundary write answered %d %s while a deciders write held the graph lock; "+
					"the boundary write committed while a deciders write held the graph lock", w.Code, w.Body)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("the boundary write neither waited for the graph lock nor answered in 10s")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit the deciders write: %v", err)
		}
		select {
		case w := <-done:
			return w
		case <-time.After(10 * time.Second):
			t.Fatal("the boundary write did not finish after the deciders write committed")
			return nil
		}
	}
	// exactlyOne checks the write skew did not happen: the rules are stored and the boundary does not bind them.
	exactlyOne := func(t *testing.T, e *unitAdminEnv, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusConflict || wireReason(t, w) != "unit_knob_locked" {
			t.Errorf("the boundary lock after the rules committed = %d %s, want 409 unit_knob_locked", w.Code, w.Body)
		}
		if e.storedBoundaryLocksDeciders() {
			t.Error("the boundary locks the deciders knob although a unit's rules were committed")
		}
		if got := e.storedDeciders(e.a1); !slices.Equal(kindsOf(got), []string{"egress_domain"}) {
			t.Errorf("the unit's stored rules = %v, want the egress rule", got)
		}
	}

	t.Run("direct PUT", func(t *testing.T) {
		e := newUnitAdminEnv(t, false)
		w := race(t, e, func() *httptest.ResponseRecorder {
			return doSSO(t, e.srv, http.MethodPut, boundaryPath, e.alice, lockDecidersBoundaryBody)
		})
		exactlyOne(t, e, w)
	})

	t.Run("held apply", func(t *testing.T) {
		e := newUnitAdminEnv(t, true)
		ch := e.pending(e.call(e.alice, http.MethodPut, boundaryPath, lockDecidersBoundaryBody))
		w := race(t, e, func() *httptest.ResponseRecorder {
			return doSSO(t, e.srv, http.MethodPost, approvePath(ch.ID), e.bob, "")
		})
		exactlyOne(t, e, w)
		if e.changeState(ch.ID) != types.GovernanceChangePending {
			t.Errorf("the held boundary is %s after the refusal, want still pending", e.changeState(ch.ID))
		}
	})

	t.Run("control", func(t *testing.T) {
		e := newUnitAdminEnv(t, false)
		if w := e.call(e.alice, http.MethodPut, boundaryPath, lockDecidersBoundaryBody); w.Code != http.StatusOK {
			t.Fatalf("the boundary lock with no deciders write in flight = %d %s, want 200", w.Code, w.Body)
		}
		if !e.storedBoundaryLocksDeciders() {
			t.Error("the boundary does not lock the deciders knob after a 200")
		}
	})
}
