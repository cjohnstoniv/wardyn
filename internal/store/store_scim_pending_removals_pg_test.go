// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A group that is stored keeps the issuer and tenant filter of the sweeper's batch. Once its row is deleted no
// endpoint sees it again, so its owed removal rows are listed whatever issuer or tenant the person belongs to, and a
// full batch of them does not hide an own removal: it follows on the next page, once those are finished.
func TestPG_PendingGroupRemovals_ADeletedGroupsRowIsListedForAnyIssuer(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now()
	const issuer, tenant = "https://idp.example", "tenant-a"
	grp, err := st.CreateScimGroup(ctx, "eng", "Engineering", now)
	if err != nil {
		t.Fatal(err)
	}
	// A second group stays stored throughout, with a foreign person's removal of its own: the deleted group's
	// rows are listed because that group is gone, not because some group is, and this one is never listed.
	other, err := st.CreateScimGroup(ctx, "ops", "Operations", now)
	if err != nil {
		t.Fatal(err)
	}
	// The ids sort foreign issuer, foreign tenant, own.
	fIssuer := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	fTenant := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	own := uuid.MustParse("ffffffff-ffff-4fff-8fff-fffffffffffe")
	for _, p := range []struct {
		id                          uuid.UUID
		principal, issuer, tenantID string
	}{
		{fIssuer, "sub-fi", "https://idp.other.example", tenant},
		{fTenant, "sub-ft", issuer, "tenant-b"},
		{own, "sub-own", issuer, tenant},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO principal_identities (id, principal, issuer, tenant_id, email_lower) VALUES ($1, $2, $3, $4, $5)`,
			p.id, p.principal, p.issuer, p.tenantID, p.principal+"@corp.example"); err != nil {
			t.Fatal(err)
		}
		if err := st.StartGroupRemoval(ctx, grp.ID, p.id); err != nil {
			t.Fatal(err)
		}
		for _, step := range []string{store.GroupStepSessions, store.GroupStepTokens} {
			if err := st.FinishDeprovisionJob(ctx, p.id, store.JobKindGroupRemove, store.JobKey{Step: step, Target: grp.ID.String()}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	otherPerson := uuid.MustParse("00000000-0000-4000-8000-000000000003")
	if _, err := pool.Exec(ctx, `INSERT INTO principal_identities (id, principal, issuer, tenant_id, email_lower) VALUES ($1, $2, $3, $4, $5)`,
		otherPerson, "sub-op", "https://idp.other.example", tenant, "sub-op@corp.example"); err != nil {
		t.Fatal(err)
	}
	if err := st.StartGroupRemoval(ctx, other.ID, otherPerson); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{store.GroupStepSessions, store.GroupStepTokens} {
		if err := st.FinishDeprovisionJob(ctx, otherPerson, store.JobKindGroupRemove, store.JobKey{Step: step, Target: other.ID.String()}, nil); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(limit int) []uuid.UUID {
		t.Helper()
		got, err := st.PendingGroupRemovals(ctx, issuer, tenant, 0, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []uuid.UUID
		for _, p := range got {
			if p.GroupID != grp.ID {
				t.Errorf("pending removal of group %v, want %v", p.GroupID, grp.ID)
			}
			out = append(out, p.IdentityID)
		}
		return out
	}

	if got := listed(50); !slices.Equal(got, []uuid.UUID{own}) {
		t.Errorf("group stored: %v, want the own person alone", got)
	}
	if err := st.DeleteScimGroup(ctx, grp.ID); err != nil {
		t.Fatalf("delete the group: %v (only audit steps are pending)", err)
	}
	if got := listed(50); !slices.Equal(got, []uuid.UUID{fIssuer, fTenant, own}) {
		t.Errorf("group deleted: %v, want all three people", got)
	}
	first := listed(2)
	if !slices.Equal(first, []uuid.UUID{fIssuer, fTenant}) {
		t.Fatalf("a full batch of two: %v, want the two foreign people first", first)
	}
	for _, id := range first {
		if err := st.FinishDeprovisionJob(ctx, id, store.JobKindGroupRemove, store.JobKey{Step: store.GroupStepAudit, Target: grp.ID.String()}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := listed(2); !slices.Equal(got, []uuid.UUID{own}) {
		t.Errorf("the next page: %v, want the own removal the full batch put off", got)
	}
}

// A removal from a deleted group is listed whatever the person's issuer only when none of their cuts is still
// pending. A person whose sessions or tokens step is pending is listed for their own issuer alone: the foreign
// issuer's sweeper must not finish a removal that has cut nothing, and the pending cut is looked up for the same
// group only, so a pending cut on another group does not hide the person's removal from the deleted one.
func TestPG_PendingGroupRemovals_APendingCutOfAForeignPersonIsListedForTheirIssuerAlone(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now()
	const issuer, otherIssuer, thirdIssuer, tenant = "https://idp.example", "https://idp.other.example", "https://idp.third.example", "tenant-a"
	gone, err := st.CreateScimGroup(ctx, "gone", "Gone", now)
	if err != nil {
		t.Fatal(err)
	}
	// ops stays stored: C's pending removal from it is not listed for anyone but C's own issuer.
	ops, err := st.CreateScimGroup(ctx, "ops", "Operations", now)
	if err != nil {
		t.Fatal(err)
	}
	// The ids sort A, B, C, D.
	a := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	b := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	c := uuid.MustParse("00000000-0000-4000-8000-000000000003")
	d := uuid.MustParse("ffffffff-ffff-4fff-8fff-fffffffffffe")
	for _, p := range []struct {
		id                          uuid.UUID
		principal, issuer, tenantID string
	}{
		{a, "sub-a", otherIssuer, tenant},
		{b, "sub-b", issuer, "tenant-b"},
		{c, "sub-c", thirdIssuer, tenant},
		{d, "sub-d", issuer, tenant},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO principal_identities (id, principal, issuer, tenant_id, email_lower) VALUES ($1, $2, $3, $4, $5)`,
			p.id, p.principal, p.issuer, p.tenantID, p.principal+"@corp.example"); err != nil {
			t.Fatal(err)
		}
		if err := st.StartGroupRemoval(ctx, gone.ID, p.id); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(id uuid.UUID, group uuid.UUID, steps ...string) {
		t.Helper()
		for _, step := range steps {
			if err := st.FinishDeprovisionJob(ctx, id, store.JobKindGroupRemove, store.JobKey{Step: step, Target: group.String()}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	finish(a, gone.ID, store.GroupStepTokens)                          // A: sessions still pending
	finish(b, gone.ID, store.GroupStepSessions)                        // B: tokens still pending
	finish(c, gone.ID, store.GroupStepSessions, store.GroupStepTokens) // C: both cuts done, audit owed
	if err := st.StartGroupRemoval(ctx, ops.ID, c); err != nil {       // C: a pending removal from the stored group
		t.Fatal(err)
	}
	// D (the own issuer) keeps both cuts pending.

	if err := st.DeleteScimGroup(ctx, gone.ID); !errors.Is(err, store.ErrGroupRemovalOwed) {
		t.Fatalf("delete the group with cuts pending: %v, want ErrGroupRemovalOwed", err)
	}
	// The cuts are still owed; the row is removed as the delete of a group no endpoint sees any more would.
	if _, err := pool.Exec(ctx, `DELETE FROM scim_groups WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}
	listed := func(forIssuer string) []uuid.UUID {
		t.Helper()
		got, err := st.PendingGroupRemovals(ctx, forIssuer, tenant, 0, 50)
		if err != nil {
			t.Fatal(err)
		}
		var out []uuid.UUID
		for _, p := range got {
			if p.GroupID != gone.ID {
				t.Errorf("pending removal of group %v, want %v", p.GroupID, gone.ID)
			}
			out = append(out, p.IdentityID)
		}
		return out
	}

	// C, whose cuts are done, is listed for any issuer; A and B, whose cuts are not, are not listed for this one.
	if got := listed(issuer); !slices.Equal(got, []uuid.UUID{c, d}) {
		t.Errorf("own issuer: %v, want C (cuts done) and D (own, cuts pending), neither A nor B", got)
	}
	// A's issuer lists A for its own pending cut, and C as for any issuer; B and D belong to the other issuer.
	if got := listed(otherIssuer); !slices.Equal(got, []uuid.UUID{a, c}) {
		t.Errorf("A's issuer: %v, want A (own, cut pending) and C (cuts done), neither B nor D", got)
	}
}
