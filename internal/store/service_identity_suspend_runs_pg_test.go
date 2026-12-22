// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A suspension, and a hand-over, captures the identity's live runs in its own transaction with the database's clock,
// and only those: an ended run and another identity's run are not among them, a repeated suspend captures them again,
// and a change that does neither captures none. Guarded by WARDYN_TEST_PG.
func TestPG_ServiceSuspensionCapturesItsRuns(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	for _, p := range []string{"sub-s", "sub-t"} {
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: p, Issuer: "https://issuer.test", Email: p + "@corp.example"}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "susp-bot", Sponsor: "sub-s", UserType: types.UserTypeStandard, CreatedBy: "seed"}); err != nil {
		t.Fatal(err)
	}
	run := func(createdBy string, state types.RunState) uuid.UUID {
		now := time.Now().UTC()
		r, err := st.CreateRun(ctx, types.AgentRun{ID: uuid.New(), CreatedAt: now, UpdatedAt: now, CreatedBy: createdBy,
			Agent: "claude-code", ConfinementClass: types.CC2, State: state, RunnerTarget: "docker"})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		return r.ID
	}
	live := run("service:susp-bot", types.RunRunning)
	run("service:susp-bot", types.RunCompleted)
	run("service:other-bot", types.RunRunning)

	desc, yes := "nightly", true
	got, err := st.UpdateServiceIdentity(ctx, "susp-bot", store.ServiceIdentityChange{Description: &desc, By: "person-sec"})
	if err != nil || len(got.RunsToEnd) != 0 || !got.RunsCapturedAt.IsZero() {
		t.Fatalf("description change = runs %v at %v, %v; want none captured", got.RunsToEnd, got.RunsCapturedAt, err)
	}
	next := "sub-t"
	got, err = st.UpdateServiceIdentity(ctx, "susp-bot", store.ServiceIdentityChange{Sponsor: &next, By: "person-sec"})
	if err != nil || !slices.Equal(got.RunsToEnd, []uuid.UUID{live}) || got.RunsCapturedAt.Before(got.After.SponsorSince) {
		t.Fatalf("hand-over = runs %v at %v (sponsor since %v), %v; want [%s] captured after the move", got.RunsToEnd, got.RunsCapturedAt, got.After.SponsorSince, err, live)
	}
	for _, what := range []string{"suspend", "repeated suspend"} {
		got, err = st.UpdateServiceIdentity(ctx, "susp-bot", store.ServiceIdentityChange{Suspended: &yes, By: "person-sec"})
		if err != nil || !slices.Equal(got.RunsToEnd, []uuid.UUID{live}) {
			t.Fatalf("%s = runs %v, %v; want [%s]", what, got.RunsToEnd, err, live)
		}
	}
}
