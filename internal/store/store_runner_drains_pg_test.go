// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sameDrain compares two drains, the time by instant: the database returns it in its own zone.
func sameDrain(a, b types.RunnerDrain) bool {
	return a.CreatedBy == b.CreatedBy && a.Reason == b.Reason && a.CreatedAt.Equal(b.CreatedAt)
}

// A drain is set once and kept as first written, listed by runner and deleted by an undrain. A revoke leaves
// the row, inert; a runner that is not claimed cannot be drained.
func TestRunnerDrains_RevokeLeavesTheRowInert_PG(t *testing.T) {
	ctx := t.Context()
	st := store.NewPG(runsPGPoolIsolated(t))
	id := claimedRunnerOf(t, st, "owner")
	first := types.RunnerDrain{CreatedBy: "alice", CreatedAt: time.Now().UTC().Truncate(time.Microsecond), Reason: "node pool upgrade"}
	stored, set, err := st.DrainRunner(ctx, id, first)
	if err != nil || !set || !sameDrain(stored, first) {
		t.Fatalf("DrainRunner = %+v set %v, %v; want the drain as written", stored, set, err)
	}
	stored, set, err = st.DrainRunner(ctx, id, types.RunnerDrain{CreatedBy: "bob", CreatedAt: first.CreatedAt.Add(time.Hour), Reason: "later"})
	if err != nil || set || !sameDrain(stored, first) {
		t.Fatalf("a second DrainRunner = %+v set %v, %v; want the first drain unchanged", stored, set, err)
	}
	if got, err := st.RunnerDrains(ctx, []uuid.UUID{id, uuid.New()}); err != nil || len(got) != 1 || !sameDrain(got[id], first) {
		t.Fatalf("RunnerDrains = %v, %v; want the one drain", got, err)
	}
	if _, err := st.RevokeRunner(ctx, id, time.Now(), "alice", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.RunnerDrains(ctx, []uuid.UUID{id}); err != nil || !sameDrain(got[id], first) {
		t.Fatalf("RunnerDrains after a revoke = %v, %v; want the row kept", got, err)
	}
	was, cleared, err := st.UndrainRunner(ctx, id)
	if err != nil || !cleared || !sameDrain(was, first) {
		t.Fatalf("UndrainRunner = %+v cleared %v, %v; want the drain back", was, cleared, err)
	}
	if _, cleared, err := st.UndrainRunner(ctx, id); err != nil || cleared {
		t.Fatalf("a second UndrainRunner cleared %v, %v; want none", cleared, err)
	}
	unclaimed, err := st.CreateRunner(ctx, newRunner("owner"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DrainRunner(ctx, unclaimed.ID, first); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DrainRunner on an unclaimed runner = %v, want ErrNotFound", err)
	}
}

// A drain and a reservation of a new sandbox on the same runner serialize on the runner's row lock, whichever
// commits first, with a pause between the candidate read (the drain read as none) and the reservation.
func TestPG_DrainSerializesWithReservations(t *testing.T) {
	t.Run("drain commits first", func(t *testing.T) {
		ctx := context.Background()
		pg := store.NewPG(runsPGPoolIsolated(t))
		p := cappedPool(t, pg, 10)
		id := claimedRunnerOf(t, pg, "alice")
		if got, err := pg.RunnerDrains(ctx, []uuid.UUID{id}); err != nil || len(got) != 0 {
			t.Fatalf("the candidate read = %v, %v; want no drain", got, err)
		}
		queued, err := pg.CreateQueuedRun(ctx, poolRun(p, types.RunQueued, "alice"), store.RunQueueEntry{QueuedAt: time.Now().UTC(), DeadlineAt: time.Now().UTC().Add(time.Hour)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, set, err := pg.DrainRunner(ctx, id, types.RunnerDrain{CreatedBy: "admin", CreatedAt: time.Now().UTC(), Reason: "upgrade"}); err != nil || !set {
			t.Fatalf("DrainRunner = %v, %v", set, err)
		}
		r := poolRun(p, types.RunPending, "alice")
		r.RunnerID = &id
		if _, err := pg.CreateRun(ctx, r); !errors.Is(err, store.ErrRunnerDraining) {
			t.Fatalf("a create on the runner after the drain = %v, want ErrRunnerDraining", err)
		}
		onlyThere := func(context.Context, types.RunnerPool, store.RunQueueEntry) (store.QueueVerdict, error) {
			return store.QueueVerdict{Admit: true, Runners: []uuid.UUID{id}}, nil
		}
		if got, _, err := pg.PromoteRunQueue(ctx, pass(p), onlyThere); err != nil || len(got) != 0 {
			t.Fatalf("a promotion onto the drained runner = %d, %v; want none", len(got), err)
		}
		if st := runState(t, pg, queued.ID).State; st != types.RunQueued {
			t.Fatalf("the queued run is %s, want it still waiting", st)
		}
		if used, err := pg.RunnerUsage(ctx, []uuid.UUID{id}, nil, uuid.Nil); err != nil || used[id.String()].Runs != 0 {
			t.Fatalf("in use = %v, %v; want 0", used, err)
		}
	})
	t.Run("reservation commits first", func(t *testing.T) {
		pool := runsPGPoolIsolated(t)
		pg := store.NewPG(pool)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		p := cappedPool(t, pg, 10)
		id := claimedRunnerOf(t, pg, "alice")
		// The locker stands in for a reservation that read the runner undrained and holds its row lock.
		locker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = locker.Rollback(context.WithoutCancel(ctx)) }()
		if _, err := locker.Exec(ctx, `SELECT 1 FROM runners WHERE id = $1 FOR NO KEY UPDATE`, id); err != nil {
			t.Fatal(err)
		}
		waitLockWaiters := func(n int) {
			t.Helper()
			for {
				if _, err := locker.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
					t.Fatal(err)
				}
				var waiting int
				if err := locker.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting >= n {
					return
				}
				select {
				case <-ctx.Done():
					t.Fatalf("%d sessions never waited on the runner's lock", n)
				case <-time.After(time.Millisecond):
				}
			}
		}
		r := poolRun(p, types.RunPending, "alice")
		r.RunnerID = &id
		created := make(chan error, 1)
		go func() { _, err := pg.CreateRun(ctx, r); created <- err }()
		waitLockWaiters(1)
		drained := make(chan error, 1)
		go func() {
			_, _, err := pg.DrainRunner(ctx, id, types.RunnerDrain{CreatedBy: "admin", CreatedAt: time.Now().UTC(), Reason: "upgrade"})
			drained <- err
		}()
		waitLockWaiters(2)
		select {
		case err := <-drained:
			t.Fatalf("DrainRunner returned %v while a reservation held the runner's lock", err)
		default:
		}
		if err := locker.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-created; err != nil {
			t.Fatalf("the reservation that locked first = %v, want it admitted", err)
		}
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		if used, err := pg.RunnerUsage(ctx, []uuid.UUID{id}, nil, uuid.Nil); err != nil || used[id.String()].Runs != 1 {
			t.Fatalf("in use after the drain returned = %v, %v; want 1", used, err)
		}
	})
}

// A promoted run starts on the runner its promotion bound it to though that runner was drained since; a drained
// fallback is a new sandbox and is passed over.
func TestPG_PromotedRunStartsOnItsDrainedRunner(t *testing.T) {
	ctx := context.Background()
	pg := store.NewPG(runsPGPoolIsolated(t))
	p := cappedPool(t, pg, 10)
	held, other := claimedRunnerOf(t, pg, "alice"), claimedRunnerOf(t, pg, "alice")
	if _, err := pg.CreateQueuedRun(ctx, poolRun(p, types.RunQueued, "alice"), store.RunQueueEntry{QueuedAt: time.Now().UTC(), DeadlineAt: time.Now().UTC().Add(time.Hour)}, 0); err != nil {
		t.Fatal(err)
	}
	onHeld := func(context.Context, types.RunnerPool, store.RunQueueEntry) (store.QueueVerdict, error) {
		return store.QueueVerdict{Admit: true, Runners: []uuid.UUID{held}}, nil
	}
	got, _, err := pg.PromoteRunQueue(ctx, pass(p), onHeld)
	if err != nil || len(got) != 1 || got[0].Run.RunnerID == nil || *got[0].Run.RunnerID != held {
		t.Fatalf("promoted %+v, %v; want one run bound to %s", got, err, held)
	}
	for _, rid := range []uuid.UUID{held, other} {
		if _, _, err := pg.DrainRunner(ctx, rid, types.RunnerDrain{CreatedBy: "admin", CreatedAt: time.Now().UTC(), Reason: "upgrade"}); err != nil {
			t.Fatal(err)
		}
	}
	start := func(runner uuid.UUID, fallbacks ...uuid.UUID) (types.AgentRun, bool, error) {
		return pg.StartQueuedRun(ctx, got[0].Run.ID, store.QueueStart{RunnerID: &runner, RunnerFallbacks: fallbacks,
			Placement: types.PlacementLocal, ConfinementClass: types.CC2})
	}
	if _, _, err := start(other); !errors.Is(err, store.ErrRunnerDraining) {
		t.Fatalf("a start onto another drained runner alone = %v, want ErrRunnerDraining", err)
	}
	started, ok, err := start(other, held)
	if err != nil || !ok || started.RunnerID == nil || *started.RunnerID != held {
		t.Fatalf("a start offered its own runner too = %v %v on %v, want it on %s", ok, err, started.RunnerID, held)
	}
}

// A promotion that binds a run to no runner clears the runner, or the remote-hosted executor, the run's create placed
// it on while it queued: that was a preference, not a place the promotion took, so the run's start gets no drained
// runner's exemption there and lands on a fallback that is not drained. The bound promotion above keeps the exemption.
func TestPG_UnboundPromotionHoldsNoRunner(t *testing.T) {
	ctx := context.Background()
	pg := store.NewPG(runsPGPoolIsolated(t))
	p := cappedPool(t, pg, 10)
	preferred, fresh := claimedRunnerOf(t, pg, "alice"), claimedRunnerOf(t, pg, "alice")
	remote := "rp3-unbound"
	remoteRunner(t, pg, remote, sizedLimits(types.RemoteRunnerMaxRunsCeiling, 2))
	queued := poolRun(p, types.RunQueued, "alice")
	queued.RunnerID = &preferred
	onRemote := poolRun(p, types.RunQueued, "alice")
	onRemote.RunnerPoolExecutor = remote
	for _, r := range []types.AgentRun{queued, onRemote} {
		if _, err := pg.CreateQueuedRun(ctx, r, store.RunQueueEntry{QueuedAt: time.Now().UTC(), DeadlineAt: time.Now().UTC().Add(time.Hour)}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if r := runState(t, pg, queued.ID); r.RunnerID == nil || *r.RunnerID != preferred {
		t.Fatalf("the waiting run names runner %v, want its preference %s", r.RunnerID, preferred)
	}
	if r := runState(t, pg, onRemote.ID); r.RunnerPoolExecutor != remote {
		t.Fatalf("the waiting run names executor %q, want its preference %s", r.RunnerPoolExecutor, remote)
	}
	got, _, err := pg.PromoteRunQueue(ctx, pass(p), admitAll)
	if err != nil || len(got) != 2 {
		t.Fatalf("promoted %+v, %v; want both runs", got, err)
	}
	for _, g := range got {
		if g.Run.RunnerID != nil || g.Run.RunnerPoolExecutor != "" {
			t.Errorf("run %s promoted onto runner %v executor %q, want none", g.Run.ID, g.Run.RunnerID, g.Run.RunnerPoolExecutor)
		}
	}
	for _, id := range []uuid.UUID{queued.ID, onRemote.ID} {
		if r := runState(t, pg, id); r.RunnerID != nil || r.RunnerPoolExecutor != "" {
			t.Errorf("the promoted row %s names runner %v executor %q, want none", id, r.RunnerID, r.RunnerPoolExecutor)
		}
	}
	if _, _, err := pg.DrainRunner(ctx, preferred, types.RunnerDrain{CreatedBy: "admin", CreatedAt: time.Now().UTC(), Reason: "upgrade"}); err != nil {
		t.Fatal(err)
	}
	start := func(runners ...uuid.UUID) (types.AgentRun, bool, error) {
		return pg.StartQueuedRun(ctx, queued.ID, store.QueueStart{RunnerID: &runners[0], RunnerFallbacks: runners[1:],
			Placement: types.PlacementLocal, ConfinementClass: types.CC2})
	}
	if _, _, err := start(preferred); !errors.Is(err, store.ErrRunnerDraining) {
		t.Fatalf("a start onto the drained preference alone = %v, want ErrRunnerDraining", err)
	}
	started, ok, err := start(preferred, fresh)
	if err != nil || !ok || started.RunnerID == nil || *started.RunnerID != fresh {
		t.Fatalf("a start offered a runner that is not drained too = %v %v on %v, want it on %s", ok, err, started.RunnerID, fresh)
	}
}
