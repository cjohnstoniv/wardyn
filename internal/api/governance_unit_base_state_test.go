// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A held profile move depends on the chain it leaves as well as the chain it joins: the approver's before view
// resolves under the stored parent, so a limit that chain gains while the move waits changes the move's base. A
// change that keeps its parent holds the keys it was proposed with.
func TestUnitBaseStateMoveCoversTheChainItLeaves(t *testing.T) {
	spec := func(domains ...string) types.RunPolicySpec { return types.RunPolicySpec{AllowedDomains: domains} }
	oldParent := types.GovernanceUnit{ID: uuid.New(), Name: "old-parent", Ceiling: spec("pypi.org", "github.com")}
	newParent := types.GovernanceUnit{ID: uuid.New(), Name: "new-parent", Ceiling: spec("pypi.org", "github.com", "npmjs.org")}
	unit := types.GovernanceUnit{ID: uuid.New(), Name: "moving", ParentID: &oldParent.ID}
	all := []types.GovernanceUnit{oldParent, newParent, unit}

	before := computeETag(unitBaseState(all, unit.ID, &newParent.ID))
	tightened := slices.Clone(all)
	tightened[0].Ceiling = spec("pypi.org")
	if after := computeETag(unitBaseState(tightened, unit.ID, &newParent.ID)); after == before {
		t.Error("a move's base did not change when the parent it leaves lost an allowed domain")
	}

	for name, base := range map[string]*uuid.UUID{"the stored parent": &oldParent.ID, "no base": nil} {
		state, ok := unitBaseState(all, unit.ID, base).(map[string]any)
		if !ok {
			t.Fatalf("%s: base state is not a map", name)
		}
		keys := make([]string, 0, len(state))
		for k := range state {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"bases", "self"}) {
			t.Errorf("%s: base state keys = %v, want [bases self], so a change that keeps its parent keeps its hash", name, keys)
		}
	}
}
