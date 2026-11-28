// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ownerRowsStore answers the two membership reads the owner check makes from a fixed list of rows, joined to the
// fixture's units.
type ownerRowsStore struct {
	*pinPortalStore
	rows []types.GovernanceMembership
}

func (s *ownerRowsStore) ListGovernanceMemberships(context.Context) ([]types.GovernanceMembership, error) {
	return s.rows, nil
}

func (s *ownerRowsStore) ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error) {
	var out []store.MembershipMatch
	for _, m := range s.rows {
		for _, u := range s.units {
			if u.ID == m.UnitID {
				out = append(out, store.MembershipMatch{Membership: m, Unit: u})
			}
		}
	}
	return out, nil
}

// strictPinFixture is the unit-pin fixture with a strict and a plain workspace pinned to its child unit, and the
// owner whose membership rows a case sets.
type strictPinFixture struct {
	*portalPinFixture
	st                    *ownerRowsStore
	strict, plain, absent uuid.UUID
	owner                 string
}

func newStrictPinFixture(t *testing.T) *strictPinFixture {
	t.Helper()
	f := &strictPinFixture{portalPinFixture: newPinFixture(t), owner: "sub-strict-owner"}
	f.st = &ownerRowsStore{pinPortalStore: f.ps}
	f.srv.cfg.Store = f.st
	f.strict, f.plain, f.absent = uuid.New(), uuid.New(), uuid.New()
	f.ast.mu.Lock()
	f.ast.workspaces[f.strict] = types.Workspace{ID: f.strict, Name: "strict", OwningUnitID: &f.child.ID, OwningUnitStrict: true}
	f.ast.workspaces[f.plain] = types.Workspace{ID: f.plain, Name: "plain", OwningUnitID: &f.child.ID}
	f.ast.mu.Unlock()
	return f
}

// holds sets the owner's membership rows to one in each of units.
func (f *strictPinFixture) holds(units ...types.GovernanceUnit) {
	f.st.rows = nil
	for _, u := range units {
		f.st.rows = append(f.st.rows, types.GovernanceMembership{
			ID: uuid.New(), SubjectType: types.CapabilitySubjectUser, Subject: types.CanonicalUserSubject(f.owner), UnitID: u.ID,
		})
	}
}

// run is a running run of the owner in unit, launched governed.
func (f *strictPinFixture) run(unit *uuid.UUID, workspaces ...uuid.UUID) types.AgentRun {
	governed := true
	return types.AgentRun{
		ID: uuid.New(), CreatedBy: f.owner, UserType: types.UserTypeStandard, State: types.RunRunning, Agent: "claude-code",
		UnitID: unit, WorkspaceIDs: workspaces, LaunchGoverned: &governed,
	}
}

// arms is the two arms of the owner check: the owner's own session, and anyone else's call, which reads the rows.
func (f *strictPinFixture) arms() map[string]context.Context {
	return map[string]context.Context{
		"owner_session": withHumanIdentity(context.Background(), f.owner, "", oidc.RoleUser, types.UserTypeStandard, []string{}, false),
		"row_can_match": context.Background(),
	}
}

// TestOwnerStrictPinNeedsMembershipAtThePin: on both arms of the owner check, a run launched governed with a strict
// workspace (attached or by its scan link) needs a membership at or below the workspace's pin; one above it no longer
// holds the run. A recorded workspace that is gone refuses whatever the membership and however the run was launched.
// A plain pin, no workspace and a run launched ungoverned keep the parent's reach.
func TestOwnerStrictPinNeedsMembershipAtThePin(t *testing.T) {
	f := newStrictPinFixture(t)
	p := &ResolvedUnit{ID: f.child.ID, Name: f.child.Name, Chain: []unitLink{{ID: f.child.ID, Name: f.child.Name}, {ID: f.pin.ID, Name: f.pin.Name}}}
	ungoverned := false
	scanLinked := func() types.AgentRun {
		r := f.run(&f.child.ID)
		r.WorkspaceID = &f.strict
		return r
	}
	ungovernedRun := func(ids ...uuid.UUID) types.AgentRun {
		r := f.run(&f.child.ID, ids...)
		r.LaunchGoverned = &ungoverned
		return r
	}
	cases := []struct {
		name       string
		rows       []types.GovernanceUnit
		run        types.AgentRun
		wantReason string
		wantArm    string // "" keeps the case's own arm
		wantMsg    string
	}{
		{"strict, parent only", []types.GovernanceUnit{f.pin}, f.run(&f.child.ID, f.strict), reasonUnitMembershipGone, "", ""},
		{"strict by scan link, parent only", []types.GovernanceUnit{f.pin}, scanLinked(), reasonUnitMembershipGone, "", ""},
		{"strict, the child", []types.GovernanceUnit{f.child}, f.run(&f.child.ID, f.strict), "", "", ""},
		{"gone workspace, the child", []types.GovernanceUnit{f.child}, f.run(&f.child.ID, f.absent), reasonUnitMembershipGone, "workspace_gone", "without that workspace"},
		{"gone workspace, launched ungoverned", []types.GovernanceUnit{f.child}, ungovernedRun(f.absent), reasonUnitMembershipGone, "workspace_gone", ""},
		{"plain, parent only", []types.GovernanceUnit{f.pin}, f.run(&f.child.ID, f.plain), "", "", ""},
		{"none, parent only", []types.GovernanceUnit{f.pin}, f.run(&f.child.ID), "", "", ""},
		{"launched ungoverned, strict, parent only", []types.GovernanceUnit{f.pin}, ungovernedRun(f.strict), "", "", ""},
	}
	for arm, ctx := range f.arms() {
		for _, c := range cases {
			t.Run(arm+"/"+c.name, func(t *testing.T) {
				f.holds(c.rows...)
				ref, err := f.srv.ownerMembershipRefusal(ctx, c.run, p)
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if c.wantReason == "" {
					if ref != nil {
						t.Fatalf("refused %q (%s), want nil", ref.reason, ref.msg)
					}
					return
				}
				wantArm := c.wantArm
				if wantArm == "" {
					wantArm = arm
				}
				switch {
				case ref == nil:
					t.Fatalf("passed, want %q on arm %q", c.wantReason, wantArm)
				case ref.reason != c.wantReason || ref.arm != wantArm:
					t.Errorf("refused %q on arm %q, want %q on arm %q", ref.reason, ref.arm, c.wantReason, wantArm)
				case !strings.Contains(ref.msg, c.wantMsg):
					t.Errorf("message %q lacks %q", ref.msg, c.wantMsg)
				}
			})
		}
	}
}
