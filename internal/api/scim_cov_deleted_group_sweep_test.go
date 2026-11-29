// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A group delete leaves a person's audit row owed when it cannot write it. Once the group row is gone no endpoint
// sees that group again, so the sweeper finishes the row whatever issuer or tenant the person belongs to, and
// writes nothing else: no session is cut and no token is revoked for another issuer's or tenant's person.
func TestSCIMCovSweeperFinishesADeletedGroupsOwedRowForAnyIssuer(t *testing.T) {
	st := newSCIMCovStore()
	st.sweepRemovals = true
	g, own, fIssuer, fTenant, foreignTokens := scimCovForeignHolds(st)
	people := map[string]uuid.UUID{"own": own.ID, "foreign issuer": fIssuer.ID, "foreign tenant": fTenant.ID}
	for _, id := range people {
		scimCovSeedRemoval(st, g.ID, id, "")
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
	scimCovWantNoForeignCut(t, e, st, foreignTokens, fIssuer, fTenant)
}

// A removal of another issuer's or tenant's person that still has its sessions or tokens step pending is not the
// sweeper's to finish, even from a deleted group: it would cut that person's sessions and revoke their tokens.
// The row stays pending for an operator, nothing is cut, revoked or audited, while the own person's is finished.
func TestSCIMCovSweeperLeavesAForeignPersonsPendingCutAlone(t *testing.T) {
	st := newSCIMCovStore()
	st.sweepRemovals = true
	g, own, fIssuer, fTenant, foreignTokens := scimCovForeignHolds(st)
	scimCovSeedRemoval(st, g.ID, own.ID, "")
	scimCovSeedRemoval(st, g.ID, fIssuer.ID, store.GroupStepSessions)
	scimCovSeedRemoval(st, g.ID, fTenant.ID, store.GroupStepTokens)
	delete(st.groups, g.ID)
	delete(st.members, g.ID)
	e := newSCIMCovEnv(t, st)

	if err := e.srv.SweepSCIMPurge(context.Background()); err != nil {
		t.Fatalf("SweepSCIMPurge = %v", err)
	}
	if steps := st.pendingSteps(own.ID, store.JobKindGroupRemove); len(steps) != 0 {
		t.Errorf("the own person's removal is still pending: %v", steps)
	}
	for _, c := range []struct {
		name string
		id   uuid.UUID
		step string
	}{{"foreign issuer", fIssuer.ID, store.GroupStepSessions}, {"foreign tenant", fTenant.ID, store.GroupStepTokens}} {
		want := []string{c.step + "/" + g.ID.String(), store.GroupStepAudit + "/" + g.ID.String()}
		if got := st.pendingSteps(c.id, store.JobKindGroupRemove); !slices.Equal(got, want) {
			t.Errorf("the %s person's pending steps = %v, want %v left as they were", c.name, got, want)
		}
	}
	for _, ev := range e.auditRows("scim.group.member_remove") {
		if ev.Target == fIssuer.ID.String() || ev.Target == fTenant.ID.String() {
			t.Errorf("an audit row names a foreign person: %s", ev.Target)
		}
	}
	scimCovWantNoForeignCut(t, e, st, foreignTokens, fIssuer, fTenant)
}

// scimCovSeedRemoval opens a person's removal ledger from group g with every step done but the audit one and
// the pending step named (none: only the audit step is owed).
func scimCovSeedRemoval(st *scimCovStore, g, id uuid.UUID, pending string) {
	for _, step := range store.GroupRemovalSteps {
		st.jobs = append(st.jobs, &store.DeprovisionJob{
			IdentityID: id, Kind: store.JobKindGroupRemove, Step: step, Target: g.String(), Done: step != store.GroupStepAudit && step != pending,
		})
	}
}

// scimCovWantNoForeignCut fails when a foreign member's token was revoked or a cut or revoke names a foreign person.
func scimCovWantNoForeignCut(t *testing.T, e *scimCovEnv, st *scimCovStore, tokens []uuid.UUID, foreign ...store.PrincipalIdentity) {
	t.Helper()
	for _, tok := range tokens {
		if st.tokenRevoked(tok) {
			t.Errorf("a foreign member's token %v was revoked", tok)
		}
	}
	revoked, cut := e.rev.snapshot()
	for _, f := range foreign {
		for _, c := range append(revoked, cut...) {
			if strings.Contains(c, f.Principal) || (f.EmailLower != "" && strings.Contains(c, f.EmailLower)) || strings.Contains(c, f.ID.String()) {
				t.Errorf("a cut or revoke names foreign %s: %q", f.Principal, c)
			}
		}
	}
}
