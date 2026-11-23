// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration tests for migration 0400_runner_walls. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRunnerWallsStore_VersionConflict_PG: a first save needs version 0, each later save needs the stored
// version, and a stale or wrong version is ErrConflict that leaves the stored document as it was.
func TestRunnerWallsStore_VersionConflict_PG(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	rn, err := st.CreateRunner(ctx, newRunner("walls-owner"))
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.GetRunnerWalls(ctx, rn.ID); err != nil || found {
		t.Fatalf("get before any put: found=%v err=%v, want no walls and no error", found, err)
	}
	deny := func(hosts ...string) types.PersonalWallsSpec {
		return types.PersonalWallsSpec{DeniedDomains: &hosts}
	}
	if _, err := st.PutRunnerWalls(ctx, rn.ID, deny("a.example"), "admin", 3); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("first put at version 3: err = %v, want ErrConflict", err)
	}
	v1, err := st.PutRunnerWalls(ctx, rn.ID, deny("a.example"), "admin", 0)
	if err != nil || v1 != 1 {
		t.Fatalf("first put = %d, %v; want version 1", v1, err)
	}
	if _, err := st.PutRunnerWalls(ctx, rn.ID, deny("b.example"), "admin", 0); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second put at version 0: err = %v, want ErrConflict", err)
	}
	v2, err := st.PutRunnerWalls(ctx, rn.ID, deny("b.example"), "admin", v1)
	if err != nil || v2 != 2 {
		t.Fatalf("put at the stored version = %d, %v; want version 2", v2, err)
	}
	if _, err := st.PutRunnerWalls(ctx, rn.ID, deny("c.example"), "admin", v1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("put at the replaced version: err = %v, want ErrConflict", err)
	}
	got, found, err := st.GetRunnerWalls(ctx, rn.ID)
	if err != nil || !found || got.Version != v2 || got.UpdatedAt.IsZero() ||
		got.Spec.DeniedDomains == nil || len(*got.Spec.DeniedDomains) != 1 || (*got.Spec.DeniedDomains)[0] != "b.example" {
		t.Fatalf("stored walls = %+v found=%v err=%v; want only the second write at version %d", got, found, err, v2)
	}
	if err := st.DeleteRunnerWalls(ctx, rn.ID, v1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete at the replaced version: err = %v, want ErrConflict", err)
	}
	if err := st.DeleteRunnerWalls(ctx, rn.ID, v2); err != nil {
		t.Fatalf("delete at the stored version: %v", err)
	}
	if err := st.DeleteRunnerWalls(ctx, rn.ID, v2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete of nothing: err = %v, want ErrNotFound", err)
	}
	if _, err := st.PutRunnerWalls(ctx, newRunner("x").ID, deny("a.example"), "admin", 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("put for a runner that is not registered: err = %v, want ErrNotFound", err)
	}
}

// TestRunnerWallsStore_UndecodableRowIsError_PG: a stored document that does not decode as walls is an error,
// never no walls (a read that answered "none" would let a run through unnarrowed).
func TestRunnerWallsStore_UndecodableRowIsError_PG(t *testing.T) {
	pool := runsPGPool(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	rn, err := st.CreateRunner(ctx, newRunner("walls-owner"))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{`{"not_a_walls_field": true}`, `[1]`, `{"denied_domains": "a.example"}`} {
		if _, err := pool.Exec(ctx, `INSERT INTO runner_walls (runner_id, spec, updated_by) VALUES ($1, $2::jsonb, 'admin')
			ON CONFLICT (runner_id) DO UPDATE SET spec = EXCLUDED.spec`, rn.ID, doc); err != nil {
			t.Fatalf("seed %s: %v", doc, err)
		}
		if _, found, err := st.GetRunnerWalls(ctx, rn.ID); err == nil || found {
			t.Fatalf("get of %s: found=%v err=%v, want an error", doc, found, err)
		}
	}
}
