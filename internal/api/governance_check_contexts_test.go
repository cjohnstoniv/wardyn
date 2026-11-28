// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// membershipListStore serves a fixed membership list and unit list.
type membershipListStore struct {
	store.Store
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
