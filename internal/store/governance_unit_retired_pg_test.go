// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// A deleted governance unit's id is retired: no unit is made there again, so what still names it (a saved
// schedule's request, a pool use policy written from a read made before the delete) never binds a new one.
// Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A schedule whose saved request runs in a unit keeps naming it after the unit is deleted; a create at that
// id is refused, so the request's next launch finds no unit rather than a new one.
func TestPG_GovernanceUnit_ScheduleNamingARetiredUnitBindsNoNewOne(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit, err := st.UpsertGovernanceUnit(ctx, newGovernanceUnit("retired-sched-"+uuid.NewString()[:8]))
	if err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	sc := runScheduleRow("sub-retired-"+uuid.NewString()[:8], time.Now().Add(time.Hour))
	sc.Request = json.RawMessage(`{"agent":"claude-code","run_in":"` + unit.ID.String() + `"}`)
	if err := st.CreateRunSchedule(ctx, sc, 10); err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	t.Cleanup(func() { _, _ = st.DeleteRunSchedule(ctx, sc.ID) })
	if err := st.DeleteGovernanceUnit(ctx, unit.ID); err != nil {
		t.Fatalf("delete unit: %v", err)
	}
	var retired bool
	if err := st.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM retired_governance_units WHERE unit_id = $1)`, unit.ID).Scan(&retired); err != nil || !retired {
		t.Fatalf("retired row for the deleted unit = %v, %v; want one", retired, err)
	}
	again := newGovernanceUnit("retired-sched-again-" + uuid.NewString()[:8])
	again.ID = unit.ID
	if _, err := st.UpsertGovernanceUnit(ctx, again); !errors.Is(err, store.ErrGovernanceUnitRetired) {
		t.Fatalf("create at the retired id = %v, want ErrGovernanceUnitRetired", err)
	}
	if _, err := st.GetGovernanceUnit(ctx, unit.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unit at the schedule's run_in = %v, want ErrNotFound", err)
	}
	if named, err := store.GovernanceUnitIDNamedQ(ctx, st.Pool, unit.ID, uuid.Nil); err != nil || !named {
		t.Fatalf("retired id named = %v, %v; want true", named, err)
	}
}

// A pool use policy write that resolved a unit before the unit was deleted, and the id then failed to take a
// new unit, is refused under the graph lock and leaves the policy as it was.
func TestPG_PoolUsePolicy_UnitRetiredBeforeTheWriteIsRefused(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit, err := st.UpsertGovernanceUnit(ctx, newGovernanceUnit("retired-pool-"+uuid.NewString()[:8]))
	if err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	pool := orgPool(t, st, "Retired unit "+unit.ID.String()[:8])
	resolved := []types.RunnerPoolSubject{{SubjectType: types.RunnerPoolSubjectUnit, Subject: unit.ID.String()}}

	if err := st.DeleteGovernanceUnit(ctx, unit.ID); err != nil {
		t.Fatalf("delete unit: %v", err)
	}
	again := newGovernanceUnit("retired-pool-again-" + uuid.NewString()[:8])
	again.ID = unit.ID
	if _, err := st.UpsertGovernanceUnit(ctx, again); !errors.Is(err, store.ErrGovernanceUnitRetired) {
		t.Fatalf("recreate at the retired id = %v, want ErrGovernanceUnitRetired", err)
	}
	_, err = st.PutRunnerPoolUsePolicy(ctx, pool, nil, resolved, "admin")
	var gone *store.ErrUnitSubjectUnknown
	if !errors.As(err, &gone) || gone.ID != unit.ID.String() {
		t.Fatalf("the delayed policy write = %v, want ErrUnitSubjectUnknown naming %s", err, unit.ID)
	}
	if _, err := store.GetRunnerPoolUsePolicyQ(ctx, st.Pool, pool); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("policy after the refused write = %v, want none stored", err)
	}
}

// An upgrade's leftovers: a schedule and a workload saved before retired ids were kept, naming a unit
// deleted since with no retired row and no run, still name the id in every form a launch reads as it, and
// a run_in that is a name or another id does not.
func TestPG_GovernanceUnit_LegacyRunInStillNamesTheID(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	for _, form := range []func(uuid.UUID) string{
		uuid.UUID.String,
		func(id uuid.UUID) string { return strings.ToUpper(id.String()) },
		func(id uuid.UUID) string { return " {" + id.String() + "}\t" },
		func(id uuid.UUID) string { return "urn:uuid:" + id.String() },
		func(id uuid.UUID) string { return strings.ReplaceAll(id.String(), "-", "") },
	} {
		old := uuid.New()
		sc := runScheduleRow("sub-legacy-"+uuid.NewString()[:8], time.Now().Add(time.Hour))
		sc.Request = json.RawMessage(`{"agent":"claude-code","run_in":"` + form(old) + `"}`)
		if err := st.CreateRunSchedule(ctx, sc, 10); err != nil {
			t.Fatalf("create schedule: %v", err)
		}
		if named, err := store.GovernanceUnitIDNamedQ(ctx, st.Pool, old, uuid.Nil); err != nil || !named {
			t.Fatalf("schedule run_in %q: named = %v, %v; want true", form(old), named, err)
		}
		other := uuid.New()
		if _, err := st.Pool.Exec(ctx, `INSERT INTO workloads (owner, name, source, run_in, intent, digest, created_by)
			VALUES ('sub-legacy', $1, 'api', $2, '{}', 'seed', 'seed')`, "legacy-"+other.String()[:8], form(other)); err != nil {
			t.Fatal(err)
		}
		if named, err := store.GovernanceUnitIDNamedQ(ctx, st.Pool, other, uuid.Nil); err != nil || !named {
			t.Fatalf("workload run_in %q: named = %v, %v; want true", form(other), named, err)
		}
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO workloads (owner, name, source, run_in, intent, digest, created_by)
		VALUES ('sub-legacy', $1, 'api', 'platform-team', '{}', 'seed', 'seed')`, "legacy-name-"+uuid.NewString()[:8]); err != nil {
		t.Fatal(err)
	}
	if named, err := store.GovernanceUnitIDNamedQ(ctx, st.Pool, uuid.New(), uuid.Nil); err != nil || named {
		t.Fatalf("an id no run_in gives: named = %v, %v; want false", named, err)
	}
}
