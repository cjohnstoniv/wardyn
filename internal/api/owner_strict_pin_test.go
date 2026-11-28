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

// ownerRowsStore is the pin fixture's store with the membership rows a test sets: the stored rows (the row arm of
// the owner check) and the owner's own session's memberships, each joined to its unit.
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

// ownerArms are the two ways the owner check reads memberships: the owner's own session, and the stored rows
// for anyone else (or no session at all).
func ownerArms(owner string) []struct {
	arm string
	ctx context.Context
} {
	return []struct {
		arm string
		ctx context.Context
	}{
		{"owner_session", withHumanIdentity(context.Background(), owner, "", oidc.RoleUser, types.UserTypeStandard, []string{}, false)},
		{"row_can_match", context.Background()},
	}
}

// TestOwnerStrictPinNeedsMembershipAtThePin: on both arms of the owner check, a run with a strict workspace
// (attached or by its scan link) needs a membership at or below the workspace's pin; one above it does not hold
// the run. A recorded workspace that is gone refuses whatever the membership and whoever owns the run. A plain
// pin, no workspace, and an operator-owned run keep the parent's reach.
func TestOwnerStrictPinNeedsMembershipAtThePin(t *testing.T) {
	f := newPinFixture(t)
	st := &ownerRowsStore{pinPortalStore: f.ps}
	f.srv.cfg.Store = st
	strict, plain, missing := uuid.New(), uuid.New(), uuid.New()
	f.ast.mu.Lock()
	f.ast.workspaces[strict] = types.Workspace{ID: strict, Name: "strict", OwningUnitID: &f.child.ID, OwningUnitStrict: true}
	f.ast.workspaces[plain] = types.Workspace{ID: plain, Name: "plain", OwningUnitID: &f.child.ID}
	f.ast.mu.Unlock()
	p := &ResolvedUnit{ID: f.child.ID, Name: f.child.Name,
		Chain: []unitLink{{ID: f.child.ID, Name: f.child.Name}, {ID: f.pin.ID, Name: f.pin.Name}}}
	const owner = "sub-strict-owner"
	row := func(u types.GovernanceUnit) []types.GovernanceMembership {
		return []types.GovernanceMembership{{ID: uuid.New(), SubjectType: types.CapabilitySubjectUser,
			Subject: types.CanonicalUserSubject(owner), UnitID: u.ID}}
	}
	run := func(edit func(*types.AgentRun)) types.AgentRun {
		r := types.AgentRun{ID: uuid.New(), CreatedBy: owner, UserType: types.UserTypeStandard, UnitID: &f.child.ID, State: types.RunRunning}
		edit(&r)
		return r
	}
	for _, tc := range []struct {
		name    string
		rows    []types.GovernanceMembership
		run     types.AgentRun
		want    string // "" is no refusal
		wantArm string // "" is the arm under test
		wantMsg string
	}{
		{"strict, parent only", row(f.pin), run(func(r *types.AgentRun) { r.WorkspaceIDs = []uuid.UUID{strict} }), reasonUnitMembershipGone, "", ""},
		{"strict by scan link, parent only", row(f.pin), run(func(r *types.AgentRun) { r.WorkspaceID = &strict }), reasonUnitMembershipGone, "", ""},
		{"strict, the child", row(f.child), run(func(r *types.AgentRun) { r.WorkspaceIDs = []uuid.UUID{strict} }), "", "", ""},
		{"gone workspace, the child", row(f.child), run(func(r *types.AgentRun) { r.WorkspaceIDs = []uuid.UUID{missing} }),
			reasonUnitMembershipGone, "workspace_gone", "without that workspace"},
		{"gone workspace, parent only", row(f.pin), run(func(r *types.AgentRun) { r.WorkspaceIDs = []uuid.UUID{missing} }),
			reasonUnitMembershipGone, "workspace_gone", ""},
		{"gone workspace, operator-owned", row(f.child), run(func(r *types.AgentRun) {
			r.WorkspaceIDs, r.OperatorOwned = []uuid.UUID{missing}, true
		}), reasonUnitMembershipGone, "workspace_gone", ""},
		{"plain, parent only", row(f.pin), run(func(r *types.AgentRun) { r.WorkspaceIDs = []uuid.UUID{plain} }), "", "", ""},
		{"none, parent only", row(f.pin), run(func(*types.AgentRun) {}), "", "", ""},
		{"operator-owned, strict, parent only", row(f.pin), run(func(r *types.AgentRun) {
			r.WorkspaceIDs, r.OperatorOwned = []uuid.UUID{strict}, true
		}), "", "", ""},
	} {
		for _, a := range ownerArms(owner) {
			t.Run(tc.name+"/"+a.arm, func(t *testing.T) {
				st.rows = tc.rows
				ref, err := f.srv.ownerMembershipRefusal(a.ctx, tc.run, p)
				if err != nil {
					t.Fatalf("ownerMembershipRefusal: %v", err)
				}
				if tc.want == "" {
					if ref != nil {
						t.Fatalf("refused %s/%s %q, want no refusal", ref.reason, ref.arm, ref.msg)
					}
					return
				}
				wantArm := tc.wantArm
				if wantArm == "" {
					wantArm = a.arm
				}
				if ref == nil || ref.reason != tc.want || ref.arm != wantArm || !strings.Contains(ref.msg, tc.wantMsg) {
					t.Fatalf("refusal = %+v, want %s on arm %s naming %q", ref, tc.want, wantArm, tc.wantMsg)
				}
			})
		}
	}
}

// pinnedComponentStore answers the organisation component as pinned to unit (none when nil).
type pinnedComponentStore struct {
	*componentReviveStore
	unit *uuid.UUID
}

func (s *pinnedComponentStore) GetComponent(ctx context.Context, id uuid.UUID, owner string) (types.Component, error) {
	c, err := s.componentReviveStore.GetComponent(ctx, id, owner)
	c.OwningUnitID = s.unit
	return c, err
}

// TestOwnerUnitRefusesARunWhoseComponentIsGone: through ownerUnit, a run that recorded an organisation component
// is held to the unit the component is pinned to, and once the component is deleted (its run snapshot row stays)
// is refused component_gone, for any caller and for a run held to no pin.
func TestOwnerUnitRefusesARunWhoseComponentIsGone(t *testing.T) {
	f, _ := newOwnerFixture(t)
	cs := f.withRunComponents(reviveOrgRow)
	pc := &pinnedComponentStore{componentReviveStore: cs}
	f.srv.cfg.Store = pc
	// A unit under the run's own: the component is pinned to it while the owner holds only the run unit's (parent)
	// membership, which sits above the pin.
	child := types.GovernanceUnit{ID: uuid.New(), Name: "component-pin", ParentID: &f.profile.ID}
	f.rs.profiles = append(f.rs.profiles, child)
	run := f.st.run
	operator := run
	operator.OperatorOwned, operator.CreatedBy, operator.UnitID = true, "", nil

	check := func(t *testing.T, ctx context.Context, r types.AgentRun, want, wantArm string) {
		t.Helper()
		_, ref := f.srv.ownerUnit(ctx, r)
		switch {
		case want == "" && ref != nil:
			t.Errorf("refused %s/%s %q, want no refusal", ref.reason, ref.arm, ref.msg)
		case want != "" && (ref == nil || ref.reason != want || (wantArm != "" && ref.arm != wantArm)):
			t.Errorf("refusal = %+v, want %s %s", ref, want, wantArm)
		}
	}
	for _, a := range ownerArms(run.CreatedBy) {
		t.Run(a.arm, func(t *testing.T) {
			// (c) The component present and not pinned, the parent membership: no refusal.
			cs.org[reviveOrgComponent], pc.unit = true, nil
			check(t, a.ctx, run, "", "")
			// (a) Pinned to the child: the parent membership no longer holds the run.
			pc.unit = &child.ID
			check(t, a.ctx, run, reasonUnitMembershipGone, a.arm)
			// (b) Deleted, the snapshot row staying: gone, never nil.
			delete(cs.org, reviveOrgComponent)
			check(t, a.ctx, run, reasonOwnerComponentGone, "")
		})
	}
	// (d) An operator-owned run with no unit is held to no pin, but is refused once its component is gone, whoever asks.
	for name, ctx := range map[string]context.Context{
		"no session":     context.Background(),
		"another admin":  operatorCtx("sub-other-admin", "other@corp.example", oidc.RoleAdmin),
		"another person": withHumanIdentity(context.Background(), "sub-host", "", oidc.RoleUser, types.UserTypeStandard, []string{}, false),
	} {
		t.Run("operator-owned/"+name, func(t *testing.T) {
			cs.org[reviveOrgComponent], pc.unit = true, nil
			check(t, ctx, operator, "", "")
			delete(cs.org, reviveOrgComponent)
			check(t, ctx, operator, reasonOwnerComponentGone, "")
		})
	}
}

// placementStore serves the workspaces a test lists, each as stored, and answers the rest as gone.
type placementStore struct {
	*componentReviveStore
	workspaces map[uuid.UUID]types.Workspace
}

func (s *placementStore) GetWorkspace(_ context.Context, id uuid.UUID) (types.Workspace, error) {
	if ws, ok := s.workspaces[id]; ok {
		return ws, nil
	}
	return types.Workspace{}, store.ErrNotFound
}

// TestOwnerUnitGoneResourceRefusesRunsWithNoPlacement: a run with no unit, or in the Default unit a restriction put
// it in, needs no membership to be placed, but a workspace or organisation component it recorded that is gone still
// refuses it, on both arms. Such a run is held to no strict pin (a later release's rule, pinned here so a change to
// it is deliberate).
func TestOwnerUnitGoneResourceRefusesRunsWithNoPlacement(t *testing.T) {
	f, _ := newOwnerFixture(t)
	f.rs.profiles = append(f.rs.profiles, types.GovernanceUnit{ID: store.DefaultUnitID, Name: "Default"})
	cs := f.withRunComponents()
	strict, plain, missing := uuid.New(), uuid.New(), uuid.New()
	ps := &placementStore{componentReviveStore: cs, workspaces: map[uuid.UUID]types.Workspace{
		strict: {ID: strict, Name: "strict", OwningUnitID: &f.profile.ID, OwningUnitStrict: true},
		plain:  {ID: plain, Name: "plain"},
	}}
	f.srv.cfg.Store = ps
	run := func(unit *uuid.UUID, ws ...uuid.UUID) types.AgentRun {
		r := f.st.run
		r.UnitID, r.WorkspaceIDs, r.WorkspaceID = unit, ws, nil
		return r
	}
	for _, tc := range []struct {
		name     string
		run      types.AgentRun
		snapshot []types.RunComponent
		want     string // "" is no refusal
		wantArm  string
		nilUnit  bool // ownerUnit returns no unit
	}{
		{"no unit, workspace gone", run(nil, missing), nil, reasonUnitMembershipGone, "workspace_gone", true},
		{"no unit, component gone", run(nil, plain), []types.RunComponent{reviveOrgRow}, reasonOwnerComponentGone, "", true},
		{"Default unit, workspace gone", run(&store.DefaultUnitID, missing), nil, reasonUnitMembershipGone, "workspace_gone", false},
		{"no unit, recorded workspace present", run(nil, plain), nil, "", "", true},
		{"no unit, strict workspace present", run(nil, strict), nil, "", "", true},
		{"Default unit, strict workspace present", run(&store.DefaultUnitID, strict), nil, "", "", false},
	} {
		for _, a := range ownerArms(f.st.run.CreatedBy) {
			t.Run(tc.name+"/"+a.arm, func(t *testing.T) {
				cs.snapshot = tc.snapshot
				p, ref := f.srv.ownerUnit(a.ctx, tc.run)
				if tc.nilUnit && p != nil {
					t.Errorf("ownerUnit returned unit %v, want none", p.ID)
				}
				if tc.want == "" {
					if ref != nil {
						t.Fatalf("refused %s/%s %q, want no refusal", ref.reason, ref.arm, ref.msg)
					}
					return
				}
				if ref == nil || ref.reason != tc.want || ref.arm != tc.wantArm {
					t.Fatalf("refusal = %+v, want %s %s", ref, tc.want, tc.wantArm)
				}
			})
		}
	}
}

// workspaceReadFailsStore fails the read of a workspace the run records.
type workspaceReadFailsStore struct {
	*componentReviveStore
}

func (s *workspaceReadFailsStore) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	return types.Workspace{}, errors.New("connection refused")
}

// TestOwnerChecksKeepTheirReasonWhenARecordedResourceCannotBeRead: a workspace, a snapshot or an organisation
// component the run records that cannot be read does not turn into a unit read failure: an extension and a resume
// answer 503 owner_unverifiable, and a revive 503 revive_owner_authority_unreadable, none of them with the store's
// error text.
func TestOwnerChecksKeepTheirReasonWhenARecordedResourceCannotBeRead(t *testing.T) {
	for name, breakIt := range map[string]func(f *reviveFixture, cs *componentReviveStore){
		"workspace unreadable": func(f *reviveFixture, cs *componentReviveStore) {
			f.srv.cfg.Store = &workspaceReadFailsStore{componentReviveStore: cs}
		},
		"snapshot unreadable":  func(_ *reviveFixture, cs *componentReviveStore) { cs.listErr = errors.New("connection refused") },
		"component unreadable": func(_ *reviveFixture, cs *componentReviveStore) { cs.getErr = errors.New("connection refused") },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			cs := f.withRunComponents(reviveOrgRow)
			cs.org[reviveOrgComponent] = true
			breakIt(f, cs)
			run := f.st.run
			owner := withHumanIdentity(context.Background(), run.CreatedBy, ownerEmail, oidc.RoleUser, types.UserTypeStandard, []string{}, false)
			for step, ref := range map[string]*ownerRefusal{
				"extension":              f.srv.extendRefusal(context.Background(), run, false),
				"extension by the owner": f.srv.extendRefusal(owner, run, true),
				"resume":                 f.srv.resumeAuthorityRefusal(context.Background(), run),
				"resume by the owner":    f.srv.resumeAuthorityRefusal(owner, run),
			} {
				if ref == nil || ref.status != http.StatusServiceUnavailable || ref.reason != reasonOwnerUnverifiable || strings.Contains(ref.msg, "connection refused") {
					t.Errorf("%s = %+v, want 503 %s without the store's error text", step, ref, reasonOwnerUnverifiable)
				}
			}
			_, rerr := f.srv.reviveCeiling(context.Background(), run, types.ActorHuman, "sub-operator")
			if rerr == nil || rerr.status != http.StatusServiceUnavailable || rerr.reason != reasonReviveOwnerAuthorityUnreadable || strings.Contains(rerr.msg, "connection refused") {
				t.Errorf("revive = %+v, want 503 %s without the store's error text", rerr, reasonReviveOwnerAuthorityUnreadable)
			}
		})
	}
}
