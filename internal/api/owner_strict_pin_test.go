// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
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
	legacyRun := func(ids ...uuid.UUID) types.AgentRun {
		r := f.run(&f.child.ID, ids...)
		r.LaunchGoverned = nil // a row from before the launch was recorded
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
		{"legacy row in a unit, strict, parent only", []types.GovernanceUnit{f.pin}, legacyRun(f.strict), reasonUnitMembershipGone, "", ""},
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

// TestOwnerStrictPinHoldsRunsWithNoUnit: a run with no stored unit, and one in the Default unit a restriction put it
// in, meet their strict workspace's pin on both arms when launched governed; an unpinned workspace, a run launched
// ungoverned and a legacy row with no unit meet none.
func TestOwnerStrictPinHoldsRunsWithNoUnit(t *testing.T) {
	f := newStrictPinFixture(t)
	ungoverned := false
	with := func(governed *bool, ids ...uuid.UUID) types.AgentRun {
		r := f.run(nil, ids...)
		r.LaunchGoverned = governed
		return r
	}
	governed := true
	cases := []struct {
		name       string
		rows       []types.GovernanceUnit
		run        types.AgentRun
		wantReason string
		wantArm    string // "" keeps the case's own arm
	}{
		{"governed, strict, no rows", nil, with(&governed, f.strict), reasonUnitMembershipGone, ""},
		{"governed, strict, the parent only", []types.GovernanceUnit{f.pin}, with(&governed, f.strict), reasonUnitMembershipGone, ""},
		{"governed, strict, the child", []types.GovernanceUnit{f.child}, with(&governed, f.strict), "", ""},
		{"governed, plain, no rows", nil, with(&governed, f.plain), "", ""},
		{"launched ungoverned, strict, no rows", nil, with(&ungoverned, f.strict), "", ""},
		{"legacy row with no unit, strict, no rows", nil, with(nil, f.strict), "", ""},
		{"launched ungoverned, gone workspace", nil, with(&ungoverned, f.absent), reasonUnitMembershipGone, "workspace_gone"},
	}
	for arm, ctx := range f.arms() {
		for _, c := range cases {
			t.Run(arm+"/"+c.name, func(t *testing.T) {
				f.holds(c.rows...)
				p, ref := f.srv.ownerUnit(ctx, c.run)
				if c.wantReason == "" {
					if ref != nil || p != nil {
						t.Fatalf("ownerUnit = %v, %+v, want nil and nil", p, ref)
					}
					return
				}
				wantArm := c.wantArm
				if wantArm == "" {
					wantArm = arm
				}
				if ref == nil || ref.reason != c.wantReason || ref.arm != wantArm {
					t.Errorf("ownerUnit refusal = %+v, want %q on arm %q", ref, c.wantReason, wantArm)
				}
			})
		}
		t.Run(arm+"/the Default unit a restriction put the run in", func(t *testing.T) {
			f.holds()
			run := f.run(&store.DefaultUnitID, f.strict)
			ref, err := f.srv.ownerMembershipRefusal(ctx, run, nil)
			if err != nil || ref == nil || ref.reason != reasonUnitMembershipGone {
				t.Errorf("a governed Default-unit run with a strict workspace and no membership = %+v, %v, want %s", ref, err, reasonUnitMembershipGone)
			}
		})
		t.Run(arm+"/legacy row in the Default unit, strict, no rows", func(t *testing.T) {
			f.holds()
			run := f.run(&store.DefaultUnitID, f.strict)
			run.LaunchGoverned = nil // a row from before the launch was recorded; it has a unit and is not operator-owned
			ref, err := f.srv.ownerMembershipRefusal(ctx, run, nil)
			if err != nil || ref == nil || ref.reason != reasonUnitMembershipGone {
				t.Errorf("a legacy Default-unit run with a strict workspace and no membership = %+v, %v, want %s", ref, err, reasonUnitMembershipGone)
			}
		})
	}
}

// TestOwnerUnitRefusesAnOperatorRunWhoseComponentIsGone: an operator-owned run, held to no pin, is still refused
// component_gone by ownerUnit once an organisation component it recorded is deleted, and passes while it exists.
func TestOwnerUnitRefusesAnOperatorRunWhoseComponentIsGone(t *testing.T) {
	f, _ := newOwnerFixture(t)
	cs := f.withRunComponents(reviveOrgRow)
	run := f.st.run
	ungoverned := false
	run.OperatorOwned, run.CreatedBy, run.UnitID, run.LaunchGoverned = true, "", nil, &ungoverned
	for name, ctx := range map[string]context.Context{
		"no session":    context.Background(),
		"another admin": operatorCtx("sub-other-admin", "other@corp.example", oidc.RoleAdmin),
	} {
		cs.org[reviveOrgComponent] = true
		if p, ref := f.srv.ownerUnit(ctx, run); p != nil || ref != nil {
			t.Errorf("%s, component present: ownerUnit = %v, %+v, want nil and nil", name, p, ref)
		}
		delete(cs.org, reviveOrgComponent)
		if _, ref := f.srv.ownerUnit(ctx, run); ref == nil || ref.reason != reasonOwnerComponentGone {
			t.Errorf("%s, component removed: ownerUnit refusal = %+v, want %s", name, ref, reasonOwnerComponentGone)
		}
	}
}

// unreadableStrictPinStore fails the one read a case names, and answers every other as the fixture does.
type unreadableStrictPinStore struct {
	*ownerRowsStore
	workspaceErr, unitsErr error
}

func (s *unreadableStrictPinStore) GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error) {
	if s.workspaceErr != nil {
		return types.Workspace{}, s.workspaceErr
	}
	return s.ownerRowsStore.GetWorkspace(ctx, id)
}

func (s *unreadableStrictPinStore) ListGovernanceUnits(ctx context.Context) ([]types.GovernanceUnit, error) {
	if s.unitsErr != nil {
		return nil, s.unitsErr
	}
	return s.ownerRowsStore.ListGovernanceUnits(ctx)
}

// TestOwnerUnitRefusesAGovernedStrictRunWhoseReadFails: a read that fails other than as not-found, of the run's
// workspace or of the unit outline its strict pin is judged against, refuses the run as unit_unreadable (503) and
// admits nothing: it never reads as "no pin".
func TestOwnerUnitRefusesAGovernedStrictRunWhoseReadFails(t *testing.T) {
	for name, broken := range map[string]*unreadableStrictPinStore{
		"workspace read":    {workspaceErr: errors.New("connection refused")},
		"unit outline read": {unitsErr: errors.New("connection refused")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStrictPinFixture(t)
			f.holds(f.child) // a membership that would admit the run if its pin could be read
			broken.ownerRowsStore = f.st
			f.srv.cfg.Store = broken
			p, ref := f.srv.ownerUnit(context.Background(), f.run(nil, f.strict))
			if ref == nil {
				t.Fatalf("ownerUnit = %v, nil, want a refusal", p)
			}
			if ref.status != http.StatusServiceUnavailable || ref.reason != reasonOwnerUnitUnreadable {
				t.Errorf("refusal = %d %s, want 503 %s", ref.status, ref.reason, reasonOwnerUnitUnreadable)
			}
			if p != nil {
				t.Errorf("ownerUnit admitted with unit %v", p)
			}
			if strings.Contains(ref.msg, "connection refused") {
				t.Errorf("the refusal carries the store's error text: %s", ref.msg)
			}
		})
	}
}
