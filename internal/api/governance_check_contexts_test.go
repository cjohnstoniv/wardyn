// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// membershipListStore serves a fixed membership list and unit list.
type membershipListStore struct {
	unsupportedRunStore
	units []types.GovernanceUnit
	ms    []store.MembershipMatch
}

func (s membershipListStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return s.units, nil
}

func (s membershipListStore) ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error) {
	return s.ms, nil
}

// TestCheckContextsKeepsHomeUnitBesideAnElevation: a person whose only membership is a temporary
// elevation still has the Default unit as a context, and as the home one; a permanent membership
// next to the elevation leaves Default out, as before.
func TestCheckContextsKeepsHomeUnitBesideAnElevation(t *testing.T) {
	def := types.GovernanceUnit{ID: store.DefaultUnitID, Name: "Default", Kind: types.UnitKindDefault}
	team := types.GovernanceUnit{ID: uuid.New(), Name: "team", Kind: types.UnitKindUnit}
	other := types.GovernanceUnit{ID: uuid.New(), Name: "other", Kind: types.UnitKindUnit}
	end := time.Now().Add(time.Hour)
	elevated := store.MembershipMatch{Unit: team, Membership: types.GovernanceMembership{
		SubjectType: types.CapabilitySubjectUser, UnitID: team.ID, ExpiresAt: &end}}
	permanent := store.MembershipMatch{Unit: other, Membership: types.GovernanceMembership{
		SubjectType: types.CapabilitySubjectUser, UnitID: other.ID}}

	cases := map[string]struct {
		ms   []store.MembershipMatch
		want []uuid.UUID
	}{
		"only an elevation":     {[]store.MembershipMatch{elevated}, []uuid.UUID{team.ID, def.ID}},
		"elevation, permanent":  {[]store.MembershipMatch{elevated, permanent}, []uuid.UUID{team.ID, other.ID}},
		"no membership":         {nil, []uuid.UUID{def.ID}},
		"only a permanent unit": {[]store.MembershipMatch{permanent}, []uuid.UUID{other.ID}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := &Server{cfg: Config{Store: membershipListStore{units: []types.GovernanceUnit{def, team, other}, ms: c.ms}}}
			q := contextQuery{users: []string{"u"}}
			home, err := s.selectContext(context.Background(), q, contextChoice{})
			if err != nil {
				t.Fatalf("selectContext: %v", err)
			}
			got, _, err := s.checkContexts(context.Background(), q, home)
			if err != nil {
				t.Fatalf("checkContexts: %v", err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("contexts = %+v, want units %v", got, c.want)
			}
			for i, w := range c.want {
				if got[i].UnitID != w {
					t.Fatalf("context %d = %v, want %v", i, got[i].UnitID, w)
				}
			}
			if name == "only an elevation" && (!got[1].Home || got[0].Home) {
				t.Fatalf("home flags = %v/%v, want the Default unit alone home", got[0].Home, got[1].Home)
			}
		})
	}
}

// elevationOnlyStore places one person in a single membership, an elevation.
type elevationOnlyStore struct {
	govCrudStore
	ms []store.MembershipMatch
}

func (s *elevationOnlyStore) ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error) {
	return s.ms, nil
}

// TestDefaultPolicyListsContextsForAnElevationOnlyMember: GET /policies/default with no run_in answers
// the Default unit for a member whose only membership is an elevation, and still lists the elevation and
// the home unit, so the New run picker can choose either; a member with no membership at all gets no list.
func TestDefaultPolicyListsContextsForAnElevationOnlyMember(t *testing.T) {
	def := types.GovernanceUnit{ID: store.DefaultUnitID, Name: "Default", Kind: types.UnitKindDefault}
	team := types.GovernanceUnit{ID: uuid.New(), Name: "team", Kind: types.UnitKindUnit}
	end := time.Now().Add(time.Hour)
	elevated := store.MembershipMatch{Unit: team, Membership: types.GovernanceMembership{
		SubjectType: types.CapabilitySubjectUser, UnitID: team.ID, ExpiresAt: &end}}

	get := func(ms []store.MembershipMatch) defaultPolicyResponse {
		st := &elevationOnlyStore{ms: ms}
		st.profiles = []types.GovernanceUnit{def, team}
		cfg := baseTestConfig(newHarness(t), st)
		cfg.OIDC = &oidc.Authenticator{}
		cfg.DefaultPolicy = govDeployment()
		w := doSSO(t, New(cfg), http.MethodGet, "/api/v1/policies/default", govSession(t, "sub-elev", []string{"eng"}, false), "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /policies/default = %d %s", w.Code, w.Body)
		}
		var resp defaultPolicyResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	got := get([]store.MembershipMatch{elevated})
	if len(got.Contexts) != 2 || got.Contexts[0].UnitID != team.ID || got.Contexts[0].Home ||
		got.Contexts[1].UnitID != def.ID || !got.Contexts[1].Home {
		t.Errorf("contexts = %+v, want the elevation, then the Default unit as home", got.Contexts)
	}
	if got := get(nil); len(got.Contexts) != 0 {
		t.Errorf("a member no membership places got contexts %+v, want none", got.Contexts)
	}
}

// countingMembershipStore counts the membership reads it serves.
type countingMembershipStore struct {
	membershipListStore
	reads int
}

func (s *countingMembershipStore) ListMembershipsFor(ctx context.Context, u, g []string, t string) ([]store.MembershipMatch, error) {
	s.reads++
	return s.membershipListStore.ListMembershipsFor(ctx, u, g, t)
}

// TestCallerContextsReadsMembershipsOnceWithoutAnElevation: a caller the Default unit places, with no
// elevation, is answered from the one eligibility read; with an elevation the contexts are listed.
func TestCallerContextsReadsMembershipsOnceWithoutAnElevation(t *testing.T) {
	def := types.GovernanceUnit{ID: store.DefaultUnitID, Name: "Default", Kind: types.UnitKindDefault}
	team := types.GovernanceUnit{ID: uuid.New(), Name: "team", Kind: types.UnitKindUnit}
	end := time.Now().Add(time.Hour)
	elevated := store.MembershipMatch{Unit: team, Membership: types.GovernanceMembership{
		SubjectType: types.CapabilitySubjectUser, UnitID: team.ID, ExpiresAt: &end}}
	ctx := withHumanIdentity(context.Background(), "u", "", oidc.RoleUser, "", []string{}, false)

	none := &countingMembershipStore{membershipListStore: membershipListStore{units: []types.GovernanceUnit{def, team}}}
	got, err := (&Server{cfg: Config{Store: none}}).callerContexts(ctx, true)
	if err != nil || len(got) != 0 || none.reads != 1 {
		t.Fatalf("no membership: contexts %+v, err %v, %d membership reads; want none, nil, 1", got, err, none.reads)
	}
	with := &countingMembershipStore{membershipListStore: membershipListStore{units: []types.GovernanceUnit{def, team}, ms: []store.MembershipMatch{elevated}}}
	if got, err = (&Server{cfg: Config{Store: with}}).callerContexts(ctx, true); err != nil || len(got) != 2 {
		t.Fatalf("an elevation: contexts %+v, err %v; want two", got, err)
	}
}

// TestScopedEffectiveChoicePinsTheHomeUnit: a unit admin's check asks for the walls of the exact unit
// it scoped (the home pick, or run_in), and composes nothing for a unit outside the scope.
func TestScopedEffectiveChoicePinsTheHomeUnit(t *testing.T) {
	mine := types.GovernanceUnit{ID: uuid.New(), Name: "mine", Kind: types.UnitKindUnit}
	hidden := types.GovernanceUnit{ID: uuid.New(), Name: "hidden", Kind: types.UnitKindUnit}
	def := types.GovernanceUnit{ID: store.DefaultUnitID, Name: "Default", Kind: types.UnitKindDefault}
	scope := map[uuid.UUID]bool{mine.ID: true}

	if c, ok := scopedEffectiveChoice(scope, uuid.Nil, contextPick{unit: mine}); !ok || c.RunIn != mine.ID {
		t.Errorf("home in scope: choice %+v ok=%v, want run_in pinned to the home unit", c, ok)
	}
	if _, ok := scopedEffectiveChoice(scope, uuid.Nil, contextPick{unit: hidden}); ok {
		t.Error("a hidden home composed; want it left uncomposed")
	}
	if _, ok := scopedEffectiveChoice(scope, uuid.Nil, contextPick{unit: def}); ok {
		t.Error("the Default home composed for a unit admin; want it left uncomposed")
	}
	if c, ok := scopedEffectiveChoice(scope, mine.ID, contextPick{unit: hidden}); !ok || c.RunIn != mine.ID {
		t.Errorf("run_in in scope: choice %+v ok=%v, want run_in kept whatever the home is", c, ok)
	}
	if _, ok := scopedEffectiveChoice(scope, hidden.ID, contextPick{unit: mine}); ok {
		t.Error("a run_in outside the scope composed")
	}
}
