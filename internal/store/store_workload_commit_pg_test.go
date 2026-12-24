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

// A read-back of a workload's current run made while a record of the run is still committing waits for that
// record and reads its outcome, never the row as it was before a commit that then lands. No such workload, or
// another run, is not held.
func TestPG_Workload_HoldsRunWaitsForARecordStillCommitting(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	// The record's own row lock and write, not committed yet.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workloads WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE workloads SET current_run_id = $2, current_generation = 1 WHERE id = $1`, w.ID, run); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		held bool
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		held, _, err := st.WorkloadHoldsRun(ctx, "sub-a", "svc", run)
		got <- answer{held, err}
	}()
	select {
	case a := <-got:
		t.Fatalf("read-back = %+v while the record was still committing, want it to wait for the record", a)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-got:
		if a.err != nil || !a.held {
			t.Fatalf("read-back after the commit = %+v, want the run held", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read-back did not answer once the record committed")
	}
	if held, deferred, err := st.WorkloadHoldsRun(ctx, "sub-a", "svc", uuid.New()); err != nil || held || deferred {
		t.Fatalf("another run held = %v, deferred = %v (%v), want neither", held, deferred, err)
	}
	if held, deferred, err := st.WorkloadHoldsRun(ctx, "sub-a", "gone", run); err != nil || held || deferred {
		t.Fatalf("no such workload held = %v, deferred = %v (%v), want neither", held, deferred, err)
	}
}

// A custom resource's record holds only while the binding its launch was authorised under exists: a delete of
// the binding still in flight is waited for, and once it commits the record writes nothing and the claim
// still holds. Under a binding that stands the record is SetWorkloadRun's.
func TestPG_Workload_BoundRecordWaitsForABindingDeleteAndThenRefuses(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	pid := orgPool(t, st, "A")
	bind := func(ns string) store.WorkloadBinding {
		t.Helper()
		b, err := st.CreateWorkloadBinding(ctx, store.WorkloadBinding{PoolID: pid, Namespace: ns, Service: "bot", Sponsor: "sub-a", CreatedBy: "secop"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	b := bind("team-a")
	w := mustPutWorkload(t, st, workloadPut("service:bot", "web", "d1"))
	claim := mustClaim(t, st, w.ID)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	if _, err := tx.Exec(ctx, `DELETE FROM workload_bindings WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		_, err := st.SetBoundWorkloadRun(ctx, w.ID, claim, 1, run, b.ID)
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("record = %v while the binding's delete was in flight, want it to wait for the delete", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if !errors.Is(err, store.ErrWorkloadBindingGone) {
			t.Fatalf("record after the delete committed = %v, want ErrWorkloadBindingGone", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the record did not answer once the delete committed")
	}
	v, err := st.GetWorkload(ctx, "service:bot", "web")
	if err != nil || v.CurrentRunID != nil || v.CurrentGeneration != 0 || v.LaunchClaimUntil == nil {
		t.Fatalf("workload after the refused record = %+v (%v), want no run and the claim still held", v.Workload, err)
	}
	if prev, err := st.SetBoundWorkloadRun(ctx, w.ID, claim, 1, run, bind("team-b").ID); err != nil || prev != nil {
		t.Fatalf("record under a standing binding = %v, %v; want it recorded with no previous run", prev, err)
	}
	if v, err := st.GetWorkload(ctx, "service:bot", "web"); err != nil || v.CurrentRunID == nil || *v.CurrentRunID != run || v.CurrentGeneration != 1 {
		t.Fatalf("workload after the record = %+v (%v), want run %s at generation 1", v.Workload, err, run)
	}
}

// owedEndsByRun is every owed end, by run.
func owedEndsByRun(t *testing.T, st store.PG) map[uuid.UUID]store.WorkloadRunEnd {
	t.Helper()
	ends, err := st.ListWorkloadRunEnds(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	out := map[uuid.UUID]store.WorkloadRunEnd{}
	for _, e := range ends {
		out[e.RunID] = e
	}
	return out
}

// An owed end of a workload's current run that waits on nothing is what a record of unknown outcome leaves.
// The next record that replaces that run owes its end afresh: when the replacement waits in its queue, the
// end waits on it, never the stale end that would end the run while its replacement has not started. A sweep
// that listed the stale end before that record is told the end is not due. A read-back of the replaced run
// then reads it as deferred.
func TestPG_Workload_ARecordReplacesAStaleOwedEndOfItsCurrentRun(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	running := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	queued := persistRun(t, ctx, pool, newRun(types.RunQueued)).ID
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	if _, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 1, running); err != nil {
		t.Fatal(err)
	}
	if err := st.OweWorkloadRunEnd(ctx, store.WorkloadRunEnd{RunID: running, Owner: "sub-a", Name: "svc", Generation: 1, Reason: store.WorkloadEndReplaced}); err != nil {
		t.Fatal(err)
	}
	listed, _, err := st.ListDueWorkloadRunEnds(ctx, 0, nil, 10)
	if err != nil || len(listed) != 1 || listed[0].RunID != running || listed[0].AfterRunID != nil {
		t.Fatalf("due ends before the replacement = %+v (%v), want the running run's, waiting on nothing", listed, err)
	}
	mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d2"))
	if prev, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 2, queued); err != nil || prev != nil {
		t.Fatalf("queued replacement recorded = %v, %v; want no run handed back to end", prev, err)
	}
	if held, due, err := st.DropWorkloadRunEndIfHeld(ctx, listed[0].Owner, listed[0].Name, listed[0].RunID); err != nil || held || due {
		t.Fatalf("the listed end after the replacement = held %v, due %v (%v); want neither", held, due, err)
	}
	if e, ok := owedEndsByRun(t, st)[running]; !ok || e.AfterRunID == nil || *e.AfterRunID != queued {
		t.Fatalf("running run's owed end = %+v (%v), want it waiting on its queued replacement %s", e, ok, queued)
	}
	// A read-back of the replaced run reads it as the workload's once, now waiting on its replacement.
	if held, deferred, err := st.WorkloadHoldsRun(ctx, "sub-a", "svc", running); err != nil || held || !deferred {
		t.Fatalf("read-back of the replaced run = held %v, deferred %v (%v); want deferred", held, deferred, err)
	}
}

// The sweep's drop of a held run's owed end reads the workload under its row lock in the drop's own
// transaction: a record still committing that replaces the run is waited for, and the run it let go keeps
// its owed end, still due. A held run's end that waits on nothing is dropped, and an end already settled is
// not due.
func TestPG_Workload_DropIfHeldWaitsForARecordStillCommitting(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	next := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	if _, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 1, run); err != nil {
		t.Fatal(err)
	}
	owe := func() {
		t.Helper()
		if err := st.OweWorkloadRunEnd(ctx, store.WorkloadRunEnd{RunID: run, Owner: "sub-a", Name: "svc", Generation: 1, Reason: store.WorkloadEndReplaced}); err != nil {
			t.Fatal(err)
		}
	}
	owe()
	if held, due, err := st.DropWorkloadRunEndIfHeld(ctx, "sub-a", "svc", run); err != nil || !held || due {
		t.Fatalf("drop of the held run's end = held %v, due %v (%v); want held", held, due, err)
	}
	if _, ok := owedEndsByRun(t, st)[run]; ok {
		t.Fatal("the held run is still owed its end after the drop")
	}
	owe()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	// A record that replaces run, not committed yet: its row lock and write.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workloads WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE workloads SET current_run_id = $2 WHERE id = $1`, w.ID, next); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		held, due bool
		err       error
	}
	got := make(chan answer, 1)
	go func() {
		held, due, err := st.DropWorkloadRunEndIfHeld(ctx, "sub-a", "svc", run)
		got <- answer{held, due, err}
	}()
	select {
	case a := <-got:
		t.Fatalf("drop = %+v while the record was still committing, want it to wait for the record", a)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-got:
		if a.err != nil || a.held || !a.due {
			t.Fatalf("drop after the record committed = %+v, want not held and due", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the drop did not answer once the record committed")
	}
	if _, ok := owedEndsByRun(t, st)[run]; !ok {
		t.Fatal("the run the record let go lost its owed end")
	}
	if err := st.DropWorkloadRunEnd(ctx, run); err != nil {
		t.Fatal(err)
	}
	if held, due, err := st.DropWorkloadRunEndIfHeld(ctx, "sub-a", "svc", run); err != nil || held || due {
		t.Fatalf("an end already settled = held %v, due %v (%v); want neither", held, due, err)
	}
}

// A read-back that waits for a record replacing its run with a queued run reads, once that record commits,
// that the run is owed an end waiting on the replacement (deferred): the second read runs under the lock, after
// the wait, so it sees the owed end that record wrote.
func TestPG_Workload_HoldsRunReadsAReplacementCommittedDuringItsWait(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	queued := persistRun(t, ctx, pool, newRun(types.RunQueued)).ID
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	if _, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 1, run); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	// A later record, not committed yet: its row lock, its write and the end it owes run, waiting on queued.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workloads WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE workloads SET current_run_id = $2, current_generation = 2 WHERE id = $1`, w.ID, queued); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workload_run_ends (run_id, owner, name, generation, reason, after_run_id)
		VALUES ($1, 'sub-a', 'svc', 2, 'workload_replaced', $2)`, run, queued); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		held, deferred bool
		err            error
	}
	got := make(chan answer, 1)
	go func() {
		held, deferred, err := st.WorkloadHoldsRun(ctx, "sub-a", "svc", run)
		got <- answer{held, deferred, err}
	}()
	select {
	case a := <-got:
		t.Fatalf("read-back = %+v while the later record was still committing, want it to wait for the record", a)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-got:
		if a.err != nil || a.held || !a.deferred {
			t.Fatalf("read-back after the later record committed = %+v, want not held and deferred", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read-back did not answer once the later record committed")
	}
}

// A launch's queued run is recorded as its workload's in the insert's own transaction. A launch whose claim is no
// longer the workload's, whose workload is gone or whose namespace binding was deleted stores no run.
func TestPG_Workload_AQueuedInsertRecordsItsLaunchOrStoresNothing(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	p := queuePool(t, st)
	now := time.Now().UTC()
	insert := func(l *store.WorkloadLaunch) (types.AgentRun, error) {
		return st.CreateQueuedRun(store.WithWorkloadLaunch(ctx, l), poolRun(p, types.RunQueued, "sub-a"),
			store.RunQueueEntry{QueuedAt: now, DeadlineAt: now.Add(time.Hour)}, 0)
	}
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	claim, gone := mustClaim(t, st, w.ID), uuid.New()
	for name, c := range map[string]struct {
		launch store.WorkloadLaunch
		want   error
	}{
		"another claim":     {store.WorkloadLaunch{Workload: w.ID, Claim: uuid.New(), Generation: 1}, store.ErrWorkloadSuperseded},
		"deleted workload":  {store.WorkloadLaunch{Workload: uuid.New(), Claim: claim, Generation: 1}, store.ErrWorkloadSuperseded},
		"deleted namespace": {store.WorkloadLaunch{Workload: w.ID, Claim: claim, Generation: 1, Binding: &gone}, store.ErrWorkloadBindingGone},
	} {
		if _, err := insert(&c.launch); !errors.Is(err, c.want) || c.launch.RunID != uuid.Nil {
			t.Errorf("%s: insert = %v, recorded %s; want %v and nothing recorded", name, err, c.launch.RunID, c.want)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("runs stored by refused launches = %d (%v), want 0", n, err)
	}
	launch := store.WorkloadLaunch{Workload: w.ID, Claim: claim, Generation: 1}
	run, err := insert(&launch)
	if err != nil || launch.RunID != run.ID || launch.Replaced != nil {
		t.Fatalf("insert = %v, launch %+v; want the run recorded and none replaced", err, launch)
	}
	if v, err := st.GetWorkload(ctx, "sub-a", "svc"); err != nil || v.CurrentRunID == nil || *v.CurrentRunID != run.ID || v.CurrentGeneration != 1 {
		t.Fatalf("workload = %+v (%v), want it to hold %s at generation 1", v.Workload, err, run.ID)
	}
}

// A restore takes the workload's row before the owed end, as a record does: while another writer holds the
// workload, that writer can still take the owed end.
func TestPG_Workload_ARestoreLocksTheWorkloadBeforeTheOwedEnd(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	running := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	queued := persistRun(t, ctx, pool, newRun(types.RunQueued)).ID
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	if _, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 1, running); err != nil {
		t.Fatal(err)
	}
	mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d2"))
	if _, err := st.SetWorkloadRun(ctx, w.ID, mustClaim(t, st, w.ID), 2, queued); err != nil {
		t.Fatal(err)
	}
	end := owedEndsByRun(t, st)[running]

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workloads WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		ok, err := st.RestoreWorkloadRun(ctx, end, store.WorkloadRefusal{Generation: 2, Reason: "killed", At: time.Now().UTC()})
		if err == nil && !ok {
			err = errors.New("nothing restored")
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("restore = %v while another writer held the workload, want it to wait", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workload_run_ends WHERE run_id = $1 FOR UPDATE NOWAIT`, running); err != nil {
		t.Fatalf("the owed end is locked by a restore that waits for the workload: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the restore did not answer once the workload was free")
	}
}

// Taking back a recorded launch leaves a newer one alone: a claim the newer launch holds still records its run, and
// nothing is written once it has. A refused launch's run that is still live is owed its end.
func TestPG_Workload_RefusingARecordedLaunchLeavesANewerOneAlone(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	w := mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d1"))
	failed := persistRun(t, ctx, pool, newRun(types.RunQueued)).ID
	launch := store.WorkloadLaunch{Workload: w.ID, Claim: mustClaim(t, st, w.ID), Generation: 1, RunID: failed}
	if _, err := st.SetWorkloadRun(ctx, w.ID, launch.Claim, 1, failed); err != nil {
		t.Fatal(err)
	}
	refusal := store.WorkloadRefusal{Generation: 1, Reason: "internal_error", At: time.Now().UTC()}
	other := launch
	other.Generation = 2
	if ok, err := st.RefuseRecordedLaunch(ctx, other, refusal); err != nil || ok {
		t.Fatalf("refuse at another generation = %v, %v; want nothing refused", ok, err)
	}

	mustPutWorkload(t, st, workloadPut("sub-a", "svc", "d2"))
	newer := mustClaim(t, st, w.ID)
	if ok, err := st.RefuseRecordedLaunch(ctx, launch, refusal); err != nil || !ok {
		t.Fatalf("refuse while a newer launch is claimed = %v, %v; want it refused", ok, err)
	}
	v, err := st.GetWorkload(ctx, "sub-a", "svc")
	if err != nil || v.CurrentRunID != nil || v.CurrentGeneration != 0 || v.LastRefusal == nil || v.LastRefusal.Reason != refusal.Reason {
		t.Fatalf("workload = %+v (%v), want no run, a launch owed and the refusal", v.Workload, err)
	}
	if e, ok := owedEndsByRun(t, st)[failed]; !ok || e.AfterRunID != nil {
		t.Fatalf("owed end of the refused launch's live run = %+v, %v; want it owed now", e, ok)
	}
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if _, err := st.SetWorkloadRun(ctx, w.ID, newer, 2, run); err != nil {
		t.Fatalf("record the newer launch: %v", err)
	}
	if ok, err := st.RefuseRecordedLaunch(ctx, launch, refusal); err != nil || ok {
		t.Fatalf("refuse once a newer launch is recorded = %v, %v; want nothing refused", ok, err)
	}
	if v, err := st.GetWorkload(ctx, "sub-a", "svc"); err != nil || v.CurrentRunID == nil || *v.CurrentRunID != run || v.CurrentGeneration != 2 || v.LastRefusal != nil {
		t.Fatalf("workload = %+v (%v), want the newer launch's run untouched", v.Workload, err)
	}
}
