// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stalledMembersStore answers the pool's members only when the read's context ends, as a stalled database would.
type stalledMembersStore struct{ *stopPoolStore }

func (s *stalledMembersStore) ListRunnerPoolMembers(ctx context.Context, _ uuid.UUID) ([]types.RunnerPoolMember, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestResumeStopped_StalledMembershipReadIsBoundedAndReleasesTheRunLock: a POST /resume of a stopped pause whose pool
// membership read stalls ends at heldStoreCallBound with 503 owner_unverifiable, writes no denied row, leaves the
// pause (time, reason, owed start) and the runtime untouched, and releases the run's operation lock by itself, so the
// next acquire succeeds with no manual unlock.
func TestResumeStopped_StalledMembershipReadIsBoundedAndReleasesTheRunLock(t *testing.T) {
	old := heldStoreCallBound
	heldStoreCallBound = 50 * time.Millisecond
	t.Cleanup(func() { heldStoreCallBound = old })
	f := newStopFixture(t)
	f.stop(t)
	at, reason, owed := f.ss.row()
	before := f.log.snapshot()

	pool := types.RunnerPool{ID: uuid.New(), Name: "Dev machines", Scope: types.RunnerPoolUser}
	f.srv.cfg.Store = &stalledMembersStore{&stopPoolStore{stopStore: f.ss, pool: pool}}
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool.ID, "laptop-farm"

	start := time.Now()
	w := f.post(t, "resume", "")
	if w.Code != http.StatusServiceUnavailable || errorReason(w) != reasonOwnerUnverifiable {
		t.Fatalf("resume with a stalled membership read = %d %s, want 503 %s", w.Code, w.Body.String(), reasonOwnerUnverifiable)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the refusal took %v, want about heldStoreCallBound", took)
	}
	gotAt, gotReason, gotOwed := f.ss.row()
	if gotAt == nil || at == nil || !gotAt.Equal(*at) || gotReason != reason || gotOwed != owed {
		t.Errorf("pause after the refusal = %v %q owed %v; want %v %q owed %v unchanged", gotAt, gotReason, gotOwed, at, reason, owed)
	}
	if after := f.log.snapshot(); !slices.Equal(after, before) {
		t.Errorf("runtime and store calls after the refusal = %v; want none beyond %v", after, before)
	}
	if rows := f.audit.eventsFor(f.run.ID, "run.resume"); len(rows) != 0 {
		t.Errorf("run.resume rows = %+v; want none", rows)
	}
	_, unlock, ok := f.srv.tryLockRunOp(context.Background(), f.run.ID)
	if !ok {
		t.Fatal("the run's operation lock is still held after the refused resume")
	}
	unlock()
}
