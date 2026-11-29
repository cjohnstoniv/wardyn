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
