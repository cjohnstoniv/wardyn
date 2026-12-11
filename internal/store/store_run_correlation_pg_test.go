// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for agent_runs.correlation_id (migration 0254), the caller's reference for a
// run, and agent_runs.client and environment (migration 0705), the pair its launcher declared. Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_RunCorrelationID_RoundTrips: the id survives create, read and list, and a run with none reads "".
func TestPG_RunCorrelationID_RoundTrips(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	for _, id := range []string{"", "build-42/a:b"} {
		r := newRun(types.RunRunning)
		r.CorrelationID = id
		created := persistRun(t, ctx, pool, r)
		got, err := pg.GetRun(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if created.CorrelationID != id || got.CorrelationID != id {
			t.Errorf("a run created with %q read back as %q (create) and %q (get)", id, created.CorrelationID, got.CorrelationID)
		}
		found, ok, err := store.RunCorrelationID(ctx, pool, r.ID)
		if err != nil || !ok || found != id {
			t.Errorf("RunCorrelationID = %q, %v, %v; want %q", found, ok, err, id)
		}
	}
	if _, ok, err := store.RunCorrelationID(ctx, pool, uuid.New()); err != nil || ok {
		t.Errorf("an absent run: found %v, err %v; want found false", ok, err)
	}
}

// TestPG_RunCorrelationID_QueuedRunKeepsItThroughPromotion: a waiting run is written with its id, and the
// promotion that moves it to PENDING keeps it.
func TestPG_RunCorrelationID_QueuedRunKeepsItThroughPromotion(t *testing.T) {
	ctx := context.Background()
	pg := store.NewPG(runsPGPoolIsolated(t))
	p := cappedPool(t, pg, 1)
	now := time.Now().UTC()
	r := poolRun(p, types.RunQueued, "alice")
	r.CorrelationID = "queued-1"
	if queued, err := pg.CreateQueuedRun(ctx, r, store.RunQueueEntry{QueuedAt: now, DeadlineAt: now.Add(time.Hour)}, 0); err != nil || queued.CorrelationID != "queued-1" {
		t.Fatalf("queued run = %q, %v; want correlation id queued-1", queued.CorrelationID, err)
	}
	promoted, _, err := pg.PromoteRunQueue(ctx, pass(p), admitAll)
	if err != nil || len(promoted) != 1 || promoted[0].Run.CorrelationID != "queued-1" {
		t.Fatalf("promote = %+v, %v; want the one waiting run with its id", promoted, err)
	}
	if got := runState(t, pg, r.ID); got.State != types.RunPending || got.CorrelationID != "queued-1" {
		t.Errorf("promoted run is %s with id %q, want PENDING with queued-1", got.State, got.CorrelationID)
	}
}

type heldSink struct {
	mu sync.Mutex
	ev types.AuditEvent
}

func (*heldSink) Name() string { return "held" }
func (h *heldSink) Emit(_ context.Context, ev types.AuditEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ev = ev
	return nil
}

// TestPG_RunCorrelationID_SinkEnrichmentLeavesTheStoredRowAndItsChainAlone: a sink receives a run's row with
// data.correlation_id, while the row Postgres holds, and the hashes it computed, are exactly what they were
// before the fan-out.
func TestPG_RunCorrelationID_SinkEnrichmentLeavesTheStoredRowAndItsChainAlone(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	r := newRun(types.RunRunning)
	r.CorrelationID = "build-42"
	persistRun(t, ctx, pool, r)

	ev := types.AuditEvent{
		ID: uuid.New(), Time: time.Now().UTC(), RunID: &r.ID, ActorType: types.ActorSystem, Actor: "wardynd",
		Action: "run.create", Outcome: "success", Data: json.RawMessage(`{"agent":"claude-code"}`),
	}
	if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
		t.Fatal(err)
	}
	read := func() (data, prev, row string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT data::text, COALESCE(prev_hash,''), COALESCE(row_hash,'') FROM audit_events WHERE id = $1`, ev.ID).Scan(&data, &prev, &row); err != nil {
			t.Fatal(err)
		}
		return
	}
	dataBefore, prevBefore, rowBefore := read()

	sink := &heldSink{}
	fan := sinks.NewFanout(sink)
	fan.EnrichRuns(func(ctx context.Context, id uuid.UUID) (string, bool, error) {
		return store.RunCorrelationID(ctx, pool, id)
	}, nil, nil)
	if err := fan.Emit(ctx, ev); err != nil {
		t.Fatal(err)
	}

	var sent map[string]any
	if err := json.Unmarshal(sink.ev.Data, &sent); err != nil || sent[sinks.CorrelationKey] != "build-42" || sent["agent"] != "claude-code" {
		t.Errorf("the sink's data = %s (%v); want agent and correlation_id build-42", sink.ev.Data, err)
	}
	if sink.ev.RowHash != rowBefore || sink.ev.PrevHash != prevBefore {
		t.Errorf("the sink's hashes = %q/%q, want the stored %q/%q", sink.ev.PrevHash, sink.ev.RowHash, prevBefore, rowBefore)
	}
	if dataAfter, prevAfter, rowAfter := read(); dataAfter != dataBefore || prevAfter != prevBefore || rowAfter != rowBefore {
		t.Errorf("the stored row changed: data %s -> %s, hashes %s/%s -> %s/%s", dataBefore, dataAfter, prevBefore, rowBefore, prevAfter, rowAfter)
	}
}

// TestPG_PersonErasure_ClearsOnlyThatPersonsCorrelationIDs: the run_tasks erasure blanks the correlation id of
// the person's runs, counts a run whose only retained field it is, leaves another person's run alone, and
// leaves the run and the stored audit row (and its chain) as they were.
func TestPG_PersonErasure_ClearsOnlyThatPersonsCorrelationIDs(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	only := erasureRun(t, st, "alice", "") // no task, title or description: the id alone makes it count
	withTask := erasureRun(t, st, "alice", "secret one")
	bob := erasureRun(t, st, "bob", "bob's task")
	for id, ref := range map[uuid.UUID]string{only: "alice-ref-1", withTask: "alice-ref-2", bob: "bob-ref-3"} {
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET correlation_id = $2 WHERE id = $1`, id, ref); err != nil {
			t.Fatal(err)
		}
	}
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &only, ActorType: types.ActorSystem, Actor: "wardynd",
		Action: "run.create", Outcome: "success", Data: json.RawMessage(`{"agent":"claude-code"}`)}
	if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
		t.Fatal(err)
	}
	audit := func() (data, row string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT data::text, COALESCE(row_hash,'') FROM audit_events WHERE id = $1`, ev.ID).Scan(&data, &row); err != nil {
			t.Fatal(err)
		}
		return
	}
	dataBefore, rowBefore := audit()

	if n, err := st.BlankRunTasks(ctx, "alice"); err != nil || n != 2 {
		t.Fatalf("BlankRunTasks = %d, %v, want her two runs (one counted for its correlation id alone)", n, err)
	}
	for id, want := range map[uuid.UUID]string{only: "", withTask: "", bob: "bob-ref-3"} {
		if got, _, err := store.RunCorrelationID(ctx, pool, id); err != nil || got != want {
			t.Errorf("run %s correlation id %q (%v), want %q", id, got, err, want)
		}
	}
	if got, err := st.GetRun(ctx, bob); err != nil || got.Task != "bob's task" || got.CorrelationID != "bob-ref-3" {
		t.Errorf("bob's run = %+v (%v), want it unchanged", got, err)
	}
	if got, err := st.GetRun(ctx, only); err != nil || got.ID != only {
		t.Errorf("alice's run is gone: %+v (%v)", got, err)
	}
	if dataAfter, rowAfter := audit(); dataAfter != dataBefore || rowAfter != rowBefore {
		t.Errorf("the stored audit row changed: %s/%s -> %s/%s", dataBefore, rowBefore, dataAfter, rowAfter)
	}
	if n, err := st.BlankRunTasks(ctx, "alice"); err != nil || n != 0 {
		t.Errorf("a second BlankRunTasks = %d, %v, want nothing to change", n, err)
	}
}

// TestPG_RunAuditRefs: the client and environment a run is created with read back through GetRun and RunAuditRefs;
// a run with none reads "" and is found; an unknown run is not found.
func TestPG_RunAuditRefs(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	declared := newRun(types.RunRunning)
	declared.CorrelationID = "build-7"
	declared.Client = "acme"
	declared.Environment = "prod"
	created := persistRun(t, ctx, pool, declared)
	got, err := pg.GetRun(ctx, declared.ID)
	if err != nil {
		t.Fatal(err)
	}
	if created.Client != "acme" || created.Environment != "prod" || got.Client != "acme" || got.Environment != "prod" {
		t.Errorf("create read back %q/%q and get read back %q/%q, want acme/prod", created.Client, created.Environment, got.Client, got.Environment)
	}
	corr, client, env, found, err := store.RunAuditRefs(ctx, pool, declared.ID)
	if err != nil || !found || corr != "build-7" || client != "acme" || env != "prod" {
		t.Errorf("RunAuditRefs = %q, %q, %q, %v, %v; want build-7, acme, prod, found", corr, client, env, found, err)
	}

	bare := newRun(types.RunRunning)
	persistRun(t, ctx, pool, bare)
	corr, client, env, found, err = store.RunAuditRefs(ctx, pool, bare.ID)
	if err != nil || !found || corr != "" || client != "" || env != "" {
		t.Errorf("RunAuditRefs for a run with none = %q, %q, %q, %v, %v; want empty values, found", corr, client, env, found, err)
	}

	if _, _, _, found, err := store.RunAuditRefs(ctx, pool, uuid.New()); err != nil || found {
		t.Errorf("an absent run: found %v, err %v; want found false", found, err)
	}
}

// TestPG_RunsFilteredByClientEnvironment: Client and Environment exact-match the declared pair, alone or together,
// in the listing and in CountHiddenRuns.
func TestPG_RunsFilteredByClientEnvironment(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	owner := "run-context-" + uuid.NewString()

	for _, pair := range [][2]string{{"acme", "prod"}, {"acme", "dev"}, {"", ""}} {
		r := newFilterRun(owner, types.RunKilled)
		r.Client, r.Environment = pair[0], pair[1]
		created := persistRun(t, ctx, pool, r)
		stampEnded(t, ctx, pool, created.ID, types.RunKilled, timePtr(time.Now().UTC().Add(-25*time.Hour)), nil, "")
	}
	for _, tc := range []struct {
		name         string
		client, env  string
		wantListed   int
		wantKilledHi int
	}{
		{"no filter", "", "", 3, 3},
		{"client", "acme", "", 2, 2},
		{"client and environment", "acme", "prod", 1, 1},
		{"environment alone", "", "dev", 1, 1},
		{"a client no run declared", "other", "", 0, 0},
	} {
		f := store.RunFilter{Owner: owner, IncludeKilled: true, Client: tc.client, Environment: tc.env}
		got, err := pg.ListRunsFiltered(ctx, f, store.Page{})
		if err != nil || len(got) != tc.wantListed {
			t.Errorf("%s: ListRunsFiltered = %d rows, %v; want %d", tc.name, len(got), err, tc.wantListed)
		}
		f.IncludeKilled = false
		_, killedHidden, err := pg.CountHiddenRuns(ctx, f)
		if err != nil || killedHidden != tc.wantKilledHi {
			t.Errorf("%s: CountHiddenRuns killed = %d, %v; want %d", tc.name, killedHidden, err, tc.wantKilledHi)
		}
	}
}

// TestPG_EraseBlanksClientEnvironment: a person's erasure blanks the client and environment of that person's runs
// and leaves another person's alone; BlankRunTaskByID blanks one run's.
func TestPG_EraseBlanksClientEnvironment(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	alice := erasureRun(t, st, "alice", "")
	bob := erasureRun(t, st, "bob", "")
	one := erasureRun(t, st, "carol", "")
	other := erasureRun(t, st, "carol", "")
	for _, id := range []uuid.UUID{alice, bob, one, other} {
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET client = 'acme', environment = 'prod' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id uuid.UUID) (client, env string) {
		t.Helper()
		got, err := st.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Client, got.Environment
	}

	if n, err := st.BlankRunTasks(ctx, "alice"); err != nil || n != 1 {
		t.Fatalf("BlankRunTasks = %d, %v; want her one run, counted for its client and environment alone", n, err)
	}
	if c, e := read(alice); c != "" || e != "" {
		t.Errorf("alice's run reads %q/%q after her erasure, want empty", c, e)
	}
	if c, e := read(bob); c != "acme" || e != "prod" {
		t.Errorf("bob's run reads %q/%q, want acme/prod unchanged", c, e)
	}

	if err := st.BlankRunTaskByID(ctx, one); err != nil {
		t.Fatal(err)
	}
	if c, e := read(one); c != "" || e != "" {
		t.Errorf("the blanked run reads %q/%q, want empty", c, e)
	}
	if c, e := read(other); c != "acme" || e != "prod" {
		t.Errorf("the other run of the same owner reads %q/%q, want acme/prod unchanged", c, e)
	}
}

// A run marked as owing its erasure that carries only a client is still listed, and drops out once
// its client and environment are blanked.
func TestPG_RunOwingOnlyItsClientIsErased(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	id := erasureRun(t, st, "alice", "")
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET client = 'acme', tasks_erased_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	owing := func() bool {
		t.Helper()
		list, err := st.RunsOwingErasure(ctx, time.Time{}, uuid.Nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range list {
			if o.ID == id {
				return true
			}
		}
		return false
	}
	if !owing() {
		t.Fatal("a marked run carrying only a client is not listed as owing erasure")
	}
	if err := st.BlankRunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	if owing() {
		t.Error("the run is still listed after its client was blanked")
	}
}
