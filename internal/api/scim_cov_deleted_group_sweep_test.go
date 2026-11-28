// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A group delete leaves a person's audit row owed when it cannot write it. Once the group row is gone no endpoint
// sees that group again, so the sweeper finishes the row whatever issuer or tenant the person belongs to.
func TestSCIMCovSweeperFinishesADeletedGroupsOwedRowForAnyIssuer(t *testing.T) {
	st := newSCIMCovStore()
	st.sweepRemovals = true
	g, own, fIssuer, fTenant, _ := scimCovForeignHolds(st)
	people := map[string]uuid.UUID{"own": own.ID, "foreign issuer": fIssuer.ID, "foreign tenant": fTenant.ID}
	for _, id := range people {
		for _, step := range store.GroupRemovalSteps {
			st.jobs = append(st.jobs, &store.DeprovisionJob{
				IdentityID: id, Kind: store.JobKindGroupRemove, Step: step, Target: g.ID.String(), Done: step != store.GroupStepAudit,
			})
		}
	}
	delete(st.groups, g.ID)
	delete(st.members, g.ID)
	e := newSCIMCovEnv(t, st)

	if err := e.srv.SweepSCIMPurge(context.Background()); err != nil {
		t.Fatalf("SweepSCIMPurge = %v", err)
	}
	rows := e.auditRows("scim.group.member_remove")
	for name, id := range people {
		if steps := st.pendingSteps(id, store.JobKindGroupRemove); len(steps) != 0 {
			t.Errorf("the %s person's removal is still pending: %v", name, steps)
		}
		n := 0
		for _, ev := range rows {
			if ev.Target == id.String() {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the %s person has %d scim.group.member_remove rows, want one", name, n)
		}
	}
}
