// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The SCIM projection's write: the externalId is set once under the row lock, and a suspension begun with it
// survives a crash. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

const (
	scimExtA = "bbbbbbbb-0000-4000-8000-00000000000a"
	scimExtB = "bbbbbbbb-0000-4000-8000-00000000000b"
)

// Two first links of one identity race to a single externalId: the row lock settles it, the loser is
// ErrScimExternalIDConflict and writes nothing, and a repeat of the winner's id is no change.
func TestPG_ApplyIdentityUpdate_ExternalIDIsSetOnce(t *testing.T) {
	st := store.NewPG(runsPGPoolIsolated(t))
	ctx := context.Background()
	row := signedIn(t, st, "sub-ext", "ext@corp.example", leaverOID)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, ext := range []string{scimExtA, scimExtB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = st.ApplyIdentityUpdate(ctx, row.ID, store.IdentityUpdate{ExternalID: ext}, time.Now().UTC())
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, store.ErrScimExternalIDConflict):
			t.Fatalf("competing first link = %v, want success or ErrScimExternalIDConflict", err)
		}
	}
	got, err := st.GetIdentity(ctx, row.ID)
	if err != nil || won != 1 || (got.ScimExternalID != scimExtA && got.ScimExternalID != scimExtB) {
		t.Fatalf("after the race: %d winners, external id %q, %v; want one winner holding its id", won, got.ScimExternalID, err)
	}
	if _, err := st.ApplyIdentityUpdate(ctx, row.ID, store.IdentityUpdate{ExternalID: got.ScimExternalID}, time.Now().UTC()); err != nil {
		t.Errorf("a repeat of the winning id = %v, want no error", err)
	}
	other := scimExtA
	if got.ScimExternalID == scimExtA {
		other = scimExtB
	}
	if _, err := st.ApplyIdentityUpdate(ctx, row.ID, store.IdentityUpdate{ExternalID: other}, time.Now().UTC()); !errors.Is(err, store.ErrScimExternalIDConflict) {
		t.Errorf("a different id on a bound row = %v, want ErrScimExternalIDConflict", err)
	}
}

// A projection with Suspend leaves the identity deactivated and its cutoff step pending when it commits, so the
// sweeper lists it and the first step of the suspension still runs against it.
func TestPG_ApplyIdentityUpdate_SuspendIsDurableWithTheProjection(t *testing.T) {
	st := store.NewPG(runsPGPoolIsolated(t))
	ctx := context.Background()
	row := signedIn(t, st, "sub-leaver", "leaver@corp.example", leaverOID)
	got, err := st.ApplyIdentityUpdate(ctx, row.ID, store.IdentityUpdate{UserName: "renamed", Suspend: true}, time.Now().UTC())
	if err != nil || got.DeactivatedAt == nil || got.ScimUserName != "renamed" {
		t.Fatalf("projection with Suspend = %+v, %v; want the rename and a deactivation", got, err)
	}
	jobs, err := st.ListDeprovisionJobs(ctx, row.ID, store.JobKindSuspend)
	if err != nil || len(jobs) != 1 || jobs[0].Step != store.JobStepCutoff || jobs[0].Done {
		t.Fatalf("ledger = %+v, %v; want one pending cutoff step", jobs, err)
	}
	pending, err := st.PendingLeavers(ctx, idIssuer, idTenant, 0, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != row.ID {
		t.Fatalf("pending leavers = %+v, %v; want the identity", pending, err)
	}
	plan := store.SuspendPlan{IdentityID: row.ID, Principal: "sub-leaver", Principals: []string{"sub-leaver"}, CutoffSubs: []string{"sub-leaver"}, ResumeOf: got.DeactivatedAt}
	if _, err := st.SuspendIdentity(ctx, plan); err != nil {
		t.Fatalf("the sweeper's resume = %v", err)
	}
	if jobs, _ = st.ListDeprovisionJobs(ctx, row.ID, store.JobKindSuspend); len(jobs) != 1 || !jobs[0].Done {
		t.Errorf("ledger after the resume = %+v; want the cutoff step done", jobs)
	}
	if !cutoffs(t, st)["sub-leaver"] {
		t.Errorf("the resume wrote no session cutoff")
	}
	again, err := st.ApplyIdentityUpdate(ctx, row.ID, store.IdentityUpdate{Suspend: true}, time.Now().UTC())
	if err != nil || again.DeactivatedAt == nil || !again.DeactivatedAt.Equal(*got.DeactivatedAt) {
		t.Errorf("a repeat on a suspended identity = %+v, %v; want the deactivation untouched", again, err)
	}
}
