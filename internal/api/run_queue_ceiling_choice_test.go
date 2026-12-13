// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// twoUnitStore is a person who belongs to two units, so the context a run resolves depends on its choice.
type twoUnitStore struct {
	*capStore
	matches []store.MembershipMatch
}

func (s twoUnitStore) ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error) {
	return s.matches, nil
}

// A person's queued runs in two units are judged under their own unit's ceiling, in either order of
// processing, and the pass reads each choice's ceiling once.
func TestQueueCeilingFollowsTheLaunchChoice(t *testing.T) {
	a := types.GovernanceUnit{ID: uuid.New(), Name: "alpha", Kind: types.UnitKindUnit, Ceiling: govProfileSpec()}
	b := types.GovernanceUnit{ID: uuid.New(), Name: "beta", Kind: types.UnitKindUnit, Ceiling: govProfileSpec()}
	st := twoUnitStore{
		capStore: &capStore{govTier: types.CapabilitySubjectUser, govGraph: []types.GovernanceUnit{a, b}},
		matches:  []store.MembershipMatch{treeMatch(a, types.CapabilitySubjectUser), treeMatch(b, types.CapabilitySubjectUser)},
	}
	srv := &Server{cfg: Config{DefaultPolicy: govDeployment(), Store: st}}
	for name, order := range map[string][]uuid.UUID{"alpha first": {a.ID, b.ID}, "beta first": {b.ID, a.ID}} {
		t.Run(name, func(t *testing.T) {
			ctx := withQueueOwner(withQueuePass(govMemberCtx([]string{"eng"}, false)), "bob", nil)
			for range 2 {
				for _, unit := range order {
					c, err := srv.queueCeiling(ctx, queuedLaunch{RunIn: unit}.contextChoice())
					if err != nil {
						t.Fatal(err)
					}
					if c.Unit == nil || c.Unit.ID != unit {
						t.Errorf("ceiling of the run in %s resolved unit %v", unit, c.Unit)
					}
				}
			}
		})
	}
}
