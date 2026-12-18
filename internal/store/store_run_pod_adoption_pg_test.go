// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for run_pod_adoptions: the terms of a run that adopts a pod Wardyn released. Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func podAdoptionFixture() *types.RunPodAdoption {
	d := "sha256:" + strings.Repeat("d", 64)
	return &types.RunPodAdoption{
		Namespace:    "team-a",
		TicketSHA256: bytes.Repeat([]byte{7}, 32),
		Containers: []types.RunAdoptedContainer{
			{Name: "agent", Image: "registry.example.com/team/agent@" + d, CPUMillis: 500, MemoryMiB: 512,
				ImageAdmission: admissionVerdictFixture()},
			{Name: "side", Image: "registry.example.com/team/side@" + d, CPUMillis: 250, MemoryMiB: 256},
		},
	}
}

func podAdoptionRun(t *testing.T) (context.Context, store.PG, types.AgentRun) {
	t.Helper()
	pool := runsPGPool(t)
	ctx := context.Background()
	r := newRun(types.RunPending)
	r.PodAdoption = podAdoptionFixture()
	persistRun(t, ctx, pool, r)
	return ctx, store.NewPG(pool), r
}

// TestRunPodAdoptionInsertWithRun_PG: a run created with an adoption has its row, and it reads back as given.
func TestRunPodAdoptionInsertWithRun_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	r := newRun(types.RunPending)
	r.PodAdoption = podAdoptionFixture()
	created := persistRun(t, ctx, pool, r)
	if created.PodAdoption == nil {
		t.Fatal("the created run does not carry its adoption")
	}
	got, err := pg.RunPodAdoption(ctx, r.ID)
	if err != nil || got == nil {
		t.Fatalf("read = %+v, %v; want the adoption", got, err)
	}
	want := r.PodAdoption
	if got.Namespace != want.Namespace || !bytes.Equal(got.TicketSHA256, want.TicketSHA256) ||
		!reflect.DeepEqual(got.Containers, want.Containers) || got.PodUID != "" || got.BoundAt != nil || got.Refusal != "" {
		t.Errorf("read back %+v; want %+v unbound", got, want)
	}
	none := persistRun(t, ctx, pool, newRun(types.RunPending))
	if got, err := pg.RunPodAdoption(ctx, none.ID); err != nil || got != nil {
		t.Errorf("a run with no adoption read %+v (%v); want nil, nil", got, err)
	}
}

// TestRunPodAdoptionRollsBackWithRun_PG: a create that fails after the adoption is written leaves no row.
func TestRunPodAdoptionRollsBackWithRun_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	r := newRun(types.RunPending)
	r.PodAdoption = podAdoptionFixture()
	r.InputIDs = []uuid.UUID{uuid.New()} // no such input: the bind fails after the adoption row is written
	if _, err := store.NewPG(pool).CreateRun(ctx, r); !errors.Is(err, store.ErrRunInputUnavailable) {
		t.Fatalf("create = %v; want ErrRunInputUnavailable", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_pod_adoptions WHERE run_id = $1`, r.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("run_pod_adoptions rows after the failed create = %d (%v); want 0", n, err)
	}
}

// TestBindRunPodAdoption_PG: the first bind sets the pod; the same uid again is nil, another uid is refused; a
// refused row cannot bind and a bound row cannot be refused; no row is not found.
func TestBindRunPodAdoption_PG(t *testing.T) {
	ctx, pg, r := podAdoptionRun(t)
	if err := pg.BindRunPodAdoption(ctx, r.ID, "pod-a", "uid-1"); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	got, err := pg.RunPodAdoption(ctx, r.ID)
	if err != nil || got.PodName != "pod-a" || got.PodUID != "uid-1" || got.BoundAt == nil {
		t.Fatalf("after bind %+v (%v); want pod-a, uid-1 and a bound_at", got, err)
	}
	if err := pg.BindRunPodAdoption(ctx, r.ID, "pod-a", "uid-1"); err != nil {
		t.Errorf("the same uid again = %v; want nil", err)
	}
	if err := pg.BindRunPodAdoption(ctx, r.ID, "pod-b", "uid-2"); !errors.Is(err, store.ErrPodAdoptionBound) {
		t.Errorf("another uid = %v; want ErrPodAdoptionBound", err)
	}
	if err := pg.RefuseRunPodAdoption(ctx, r.ID, "late"); !errors.Is(err, store.ErrPodAdoptionBound) {
		t.Errorf("refuse on a bound row = %v; want ErrPodAdoptionBound", err)
	}
	after, err := pg.RunPodAdoption(ctx, r.ID)
	if err != nil || !reflect.DeepEqual(after, got) {
		t.Errorf("row after the refused refusal %+v (%v); want it unchanged %+v", after, err, got)
	}

	ctx, pg, r = podAdoptionRun(t)
	if err := pg.RefuseRunPodAdoption(ctx, r.ID, "no pod"); err != nil {
		t.Fatalf("refuse: %v", err)
	}
	if err := pg.RefuseRunPodAdoption(ctx, r.ID, "again"); err != nil {
		t.Errorf("refuse twice = %v; want nil", err)
	}
	if cur, err := pg.RunPodAdoption(ctx, r.ID); err != nil || cur.Refusal != "no pod" {
		t.Errorf("refusal after a second refuse = %+v (%v); want the first reason kept", cur, err)
	}
	if err := pg.BindRunPodAdoption(ctx, r.ID, "pod-a", "uid-1"); !errors.Is(err, store.ErrPodAdoptionRefused) {
		t.Errorf("bind on a refused row = %v; want ErrPodAdoptionRefused", err)
	}

	missing := uuid.New()
	if err := pg.BindRunPodAdoption(ctx, missing, "pod-a", "uid-1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("bind with no row = %v; want ErrNotFound", err)
	}
	if err := pg.RefuseRunPodAdoption(ctx, missing, "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("refuse with no row = %v; want ErrNotFound", err)
	}
}

// TestRunPodAdoptionChecks_PG: the database refuses a short hash, too many containers and a bad namespace.
func TestRunPodAdoptionChecks_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	cases := map[string]func(a *types.RunPodAdoption){
		"a 31-byte hash":        func(a *types.RunPodAdoption) { a.TicketSHA256 = a.TicketSHA256[:31] },
		"17 containers":         func(a *types.RunPodAdoption) { a.Containers = make([]types.RunAdoptedContainer, 17) },
		"no containers":         func(a *types.RunPodAdoption) { a.Containers = nil },
		"an upper-case name":    func(a *types.RunPodAdoption) { a.Namespace = "Team-A" },
		"a name ending in dash": func(a *types.RunPodAdoption) { a.Namespace = "team-" },
	}
	for name, mutate := range cases {
		r := newRun(types.RunPending)
		r.PodAdoption = podAdoptionFixture()
		mutate(r.PodAdoption)
		if _, err := store.NewPG(pool).CreateRun(ctx, r); err == nil {
			t.Errorf("%s: create succeeded; want the database to refuse it", name)
			_, _ = pool.Exec(ctx, `DELETE FROM agent_runs WHERE id=$1`, r.ID)
			continue
		}
		// The run row and the adoption row are written together: a refused adoption row leaves no run behind.
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE id=$1`, r.ID).Scan(&rows); err != nil {
			t.Fatalf("%s: counting run rows: %v", name, err)
		}
		if rows != 0 {
			t.Errorf("%s: %d agent_runs rows survive the refused create; want 0", name, rows)
		}
	}
}
