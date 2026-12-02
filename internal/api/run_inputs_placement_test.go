// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run with inputs is placed by capability: a pool of mixed members keeps the ones that stage inputs, and a pool
// with none of them refuses with the placement capability reason.

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestPlacementDemand_InputsKeepOnlyStagingTargets(t *testing.T) {
	stages := target("stages", false, true, 1000, 1024, types.CC1)
	stages.facts.StagesInputs = true
	plain := target("plain", false, true, 1000, 1024, types.CC1)
	for _, tc := range []struct {
		name   string
		pool   []poolTarget
		inputs bool
		want   []string
		reason placement.Reason
	}{
		{"a mixed pool keeps the stager", []poolTarget{plain, stages}, true, []string{"stages"}, ""},
		{"a pool with no stager refuses", []poolTarget{plain}, true, nil, placement.ReasonPlacementCapability},
		{"a run without inputs keeps both", []poolTarget{plain, stages}, false, []string{"plain", "stages"}, ""},
	} {
		d := demand(types.CC1, "", 0, 0)
		d.inputs = tc.inputs
		got, reason := eligibleTargets(tc.pool, d)
		if len(got) != len(tc.want) || (len(tc.want) == 0 && reason != tc.reason) {
			t.Errorf("%s: eligible %v (%q), want %v (%q)", tc.name, ids(got), reason, tc.want, tc.reason)
			continue
		}
		for i, id := range tc.want {
			if got[i].id != id {
				t.Errorf("%s: eligible %v, want %v", tc.name, ids(got), tc.want)
			}
		}
	}
}

func TestRunnerExecution_StageInputsRidesOnlyTheExecGeneration(t *testing.T) {
	e := runnerExecution{operation: "exec"}
	if got := e.stageInputs(); got.operation != "stage_inputs" {
		t.Errorf("stageInputs operation = %q, want stage_inputs", got.operation)
	}
	if got := (runnerExecution{operation: "start"}).stageInputs(); got != (runnerExecution{}) {
		t.Errorf("a non-exec generation was lent to staging: %+v", got)
	}
}
