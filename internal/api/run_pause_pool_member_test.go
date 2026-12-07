// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// resumePoolStore is resumeRecheckStore with a runner pool's members and name, as a resume's membership check reads them.
type resumePoolStore struct {
	*resumeRecheckStore
	store.RunnerPoolStore
	pool    types.RunnerPool
	members []types.RunnerPoolMember
	readErr error
}

func (s *resumePoolStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, s.readErr
}

func (s *resumePoolStore) GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error) {
	return s.pool, nil
}

// newResumePoolFixture is newResumeRecheckFixture with its run placed on pool "Dev machines" and on runner rid (a
// remote-hosted runner, so the run needs no runner row) that is, to begin with, a member of it.
func newResumePoolFixture(t *testing.T, rid string) (*pauseFixture, *resumePoolStore) {
	t.Helper()
	f, rs := newResumeRecheckFixture(t, types.GovernanceUnit{ID: uuid.New(), Name: "contractors"}, false)
	pool := types.RunnerPool{ID: uuid.New(), Name: "Dev machines", Scope: types.RunnerPoolUser}
	ps := &resumePoolStore{resumeRecheckStore: rs, pool: pool, members: []types.RunnerPoolMember{{PoolID: pool.ID, RemoteRunnerID: rid}}}
	f.srv.cfg.Store = ps
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool.ID, rid
	return f, ps
}

// TestResumeRun_RefusedForARunnerRemovedFromItsPool: a paused run whose runner was removed from the pool the run
// was placed in thaws nothing, stays paused, and answers 409 run_runner_left_pool with a sentence naming the pool and one
// run.resume denied row; with the runner added back, the same resume goes through.
func TestResumeRun_RefusedForARunnerRemovedFromItsPool(t *testing.T) {
	f, ps := newResumePoolFixture(t, "laptop-farm")
	joined := ps.members
	ps.members = nil // removed

	err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusConflict || refused.ref.reason != reasonRunnerLeftPool ||
		!strings.Contains(refused.ref.msg, "Dev machines") {
		t.Fatalf("resume of a run whose runner left its pool = %v, want a 409 %s refusal naming the pool", err, reasonRunnerLeftPool)
	}
	if _, thaws := f.rn.counts(); thaws != 0 {
		t.Errorf("thaws = %d, want 0: a refused resume never thaws the agent", thaws)
	}
	if pausedAt, _ := f.st.paused(); pausedAt == nil {
		t.Error("the pause was cleared by a refused resume")
	}
	rows := f.rows("run.resume", "denied")
	if len(rows) != 1 || leaseAuditData(t, rows[0])["refusal"] != reasonRunnerLeftPool {
		t.Errorf("run.resume denied rows = %+v, want one with refusal %s", rows, reasonRunnerLeftPool)
	}

	ps.members = joined // added back
	if err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed"); err != nil {
		t.Fatalf("resume with the runner back in its pool = %v, want nil", err)
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d, want 1", thaws)
	}
	if pausedAt, _ := f.st.paused(); pausedAt != nil {
		t.Errorf("still paused at %v", pausedAt)
	}
}

// TestResumeRun_ClaimedRunnerRemovedFromItsPool: the same refusal for a claimed runner (RunnerID), judged by its id, and
// a run on no pool is not asked.
func TestResumeRun_ClaimedRunnerRemovedFromItsPool(t *testing.T) {
	f, ps := newResumePoolFixture(t, "")
	mine, other := uuid.New(), uuid.New()
	f.st.run.RunnerID = &mine
	ps.members = []types.RunnerPoolMember{{PoolID: ps.pool.ID, RunnerID: &other}} // someone else's runner is in it

	err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.reason != reasonRunnerLeftPool {
		t.Fatalf("resume with the run's runner not in its pool = %v, want a %s refusal", err, reasonRunnerLeftPool)
	}

	ps.members = append(ps.members, types.RunnerPoolMember{PoolID: ps.pool.ID, RunnerID: &mine}) // its own runner is a member: allowed
	if err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed"); err != nil {
		t.Fatalf("resume with the run's claimed runner in its pool = %v, want nil", err)
	}

	f.st.run.RunnerPoolID = nil // not on a pool: nothing to ask
	if err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed"); err != nil {
		t.Fatalf("resume of a run on no pool = %v, want nil", err)
	}
}

// TestResumeRun_UnreadablePoolMembershipFailsClosed: a membership that cannot be read refuses with 503
// owner_unverifiable, thaws nothing and writes no denied row.
func TestResumeRun_UnreadablePoolMembershipFailsClosed(t *testing.T) {
	f, ps := newResumePoolFixture(t, "laptop-farm")
	ps.readErr = errors.New("members unreadable")

	err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusServiceUnavailable || refused.ref.reason != reasonOwnerUnverifiable {
		t.Fatalf("resume with unreadable pool members = %v, want a 503 %s refusal", err, reasonOwnerUnverifiable)
	}
	if _, thaws := f.rn.counts(); thaws != 0 {
		t.Errorf("thaws = %d, want 0", thaws)
	}
	if rows := f.rows("run.resume", "denied"); len(rows) != 0 {
		t.Errorf("run.resume denied rows = %+v, want none", rows)
	}
}

// TestResumeRun_RunnerOfADeletedPoolIsRefusedAsThePoolNotFound: a pool that is deleted has no member to add the
// runner back to, so its refusal is the pool refusals' own (the pool is not available), never the add-it-back one.
func TestResumeRun_RunnerOfADeletedPoolIsRefusedAsThePoolNotFound(t *testing.T) {
	f, ps := newResumePoolFixture(t, "laptop-farm")
	ps.members, ps.pool.State = nil, types.RunnerPoolDeleted

	err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.reason != string(runnerpool.ReasonNotFound) || refused.ref.msg != runnerpool.NotFoundMsg() {
		t.Fatalf("resume of a run on a deleted pool = %v, want a %s refusal with the pool-not-available sentence", err, runnerpool.ReasonNotFound)
	}
	if _, thaws := f.rn.counts(); thaws != 0 {
		t.Errorf("thaws = %d, want 0", thaws)
	}
}

// TestResumeRun_StoreWithoutPoolsFailsClosed: a run bound to a pool and a runner, on a store that keeps no pools,
// cannot have its membership read, so the resume refuses 503 owner_unverifiable and thaws nothing; a run bound to a
// pool but to no runner (one this control plane's own executor holds) is not asked.
func TestResumeRun_StoreWithoutPoolsFailsClosed(t *testing.T) {
	f, rs := newResumeRecheckFixture(t, types.GovernanceUnit{ID: uuid.New(), Name: "contractors"}, false)
	pool := uuid.New()
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool, "laptop-farm"

	err := f.srv.resumeRun(context.Background(), rs, f.st.run, types.ActorSystem, "wardynd", "request_closed")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusServiceUnavailable || refused.ref.reason != reasonOwnerUnverifiable {
		t.Fatalf("resume on a store with no pools = %v, want a 503 %s refusal", err, reasonOwnerUnverifiable)
	}
	if _, thaws := f.rn.counts(); thaws != 0 {
		t.Errorf("thaws = %d, want 0", thaws)
	}
	if _, err := f.srv.runnerPoolMemberRefusal(context.Background(), f.st.run); !errors.Is(err, errPoolMembershipUnavailable) {
		t.Errorf("runnerPoolMemberRefusal error = %v, want errPoolMembershipUnavailable", err)
	}

	f.st.run.RunnerPoolExecutor = "" // bound to no runner
	if err := f.srv.resumeRun(context.Background(), rs, f.st.run, types.ActorSystem, "wardynd", "request_closed"); err != nil {
		t.Fatalf("resume of a run on a pool with no runner of its own = %v, want nil", err)
	}
}

// blockingMembersStore is resumePoolStore whose members read never answers until its context ends.
type blockingMembersStore struct{ *resumePoolStore }

func (s *blockingMembersStore) ListRunnerPoolMembers(ctx context.Context, _ uuid.UUID) ([]types.RunnerPoolMember, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestStoppedResumePoolRefusal_StalledReadIsBoundedAndReleasesTheLock: the membership read of a stopped Resume, made
// under the run's lock on a context with no deadline, ends at heldStoreCallBound: 503 owner_unverifiable, no denied
// row, and the run's lock is free again for the next acquire.
func TestStoppedResumePoolRefusal_StalledReadIsBoundedAndReleasesTheLock(t *testing.T) {
	old := heldStoreCallBound
	heldStoreCallBound = 50 * time.Millisecond
	t.Cleanup(func() { heldStoreCallBound = old })
	f, ps := newResumePoolFixture(t, "laptop-farm")
	f.srv.cfg.Store = &blockingMembersStore{ps}

	lctx, unlock, err := f.srv.lockRunOp(context.Background(), f.st.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = f.srv.stoppedResumePoolRefusal(lctx, f.st.run, types.ActorHuman, "owner")
	unlock()
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusServiceUnavailable || refused.ref.reason != reasonOwnerUnverifiable {
		t.Fatalf("stalled membership read = %v, want a 503 %s refusal", err, reasonOwnerUnverifiable)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the refusal took %v, want about heldStoreCallBound", took)
	}
	if rows := f.rows("run.resume", "denied"); len(rows) != 0 {
		t.Errorf("run.resume denied rows = %+v, want none", rows)
	}
	_, unlock2, err := f.srv.lockRunOp(context.Background(), f.st.run.ID)
	if err != nil {
		t.Fatalf("the run's lock was not released: %v", err)
	}
	unlock2()
}

// TestReviveClaimError_TellsTheThreeCausesApart: the claim's pool-membership failures answer as the early check does,
// and any other claim failure stays revive_claim_failed.
func TestReviveClaimError_TellsTheThreeCausesApart(t *testing.T) {
	f, _ := newResumePoolFixture(t, "laptop-farm")
	pool := uuid.New()
	run := f.st.run
	run.RunnerPoolID = &pool
	for _, tc := range []struct {
		name   string
		err    error
		status int
		reason string
	}{
		{"left the pool", &store.RunnerLeftPoolError{Pool: "Dev machines"}, http.StatusConflict, reasonRunnerLeftPool},
		{"deleted pool", store.ErrRunnerPoolGone, runnerpool.ReasonNotFound.Status(), string(runnerpool.ReasonNotFound)},
		{"unreadable", errors.Join(store.ErrPoolMembershipUnreadable, errors.New("boom")), http.StatusServiceUnavailable, reasonOwnerUnverifiable},
		{"other", errors.New("boom"), http.StatusServiceUnavailable, reasonReviveClaimFailed},
	} {
		rerr := f.srv.reviveClaimError(context.Background(), run, tc.err, types.ActorSystem, "test")
		if rerr == nil || rerr.status != tc.status || rerr.reason != tc.reason {
			t.Errorf("%s: reviveClaimError = %+v, want %d %s", tc.name, rerr, tc.status, tc.reason)
		}
	}
}
