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

// A target whose runtime for the requested class is exec-less (krun) is not eligible for a run with inputs, whatever it
// advertises, while a class of its that has an exec still is.
func TestPlacementDemand_InputsSkipExecLessClass(t *testing.T) {
	krun := target("krun", false, true, 1000, 1024, types.CC1, types.CC3)
	krun.facts.StagesInputs = true
	krun.facts.ExecLessClasses = []types.ConfinementClass{types.CC3}
	d := demand(types.CC3, types.CC3, 0, 0)
	d.inputs = true
	if got, reason := eligibleTargets([]poolTarget{krun}, d); len(got) != 0 || reason != placement.ReasonPlacementCapability {
		t.Errorf("CC3 on an exec-less runtime: eligible %v (%q), want none with placement_capability", ids(got), reason)
	}
	d = demand(types.CC1, types.CC1, 0, 0)
	d.inputs = true
	if got, _ := eligibleTargets([]poolTarget{krun}, d); len(got) != 1 {
		t.Errorf("CC1 on the same target: eligible %v, want it", ids(got))
	}
}

// A launch that names no class gets the organisation's default, so a candidate is held to that class's runtime and not to
// the strongest it offers: krun at CC3 does not refuse a run that was never going to be at CC3. With no default the
// strongest class still decides.
func TestPlacementDemand_InputsJudgeTheDefaultedClass(t *testing.T) {
	krun := target("krun", false, true, 1000, 1024, types.CC1, types.CC3)
	krun.facts.StagesInputs = true
	krun.facts.ExecLessClasses = []types.ConfinementClass{types.CC3}
	d := demand(types.CC1, "", 0, 0)
	d.inputs = true
	if got, reason := eligibleTargets([]poolTarget{krun}, d); len(got) != 0 || reason != placement.ReasonPlacementCapability {
		t.Errorf("no org default: eligible %v (%q), want none (the default is CC3, exec-less)", ids(got), reason)
	}
	d.orgBarrier = types.CC1
	if got, _ := eligibleTargets([]poolTarget{krun}, d); len(got) != 1 {
		t.Errorf("org default CC1: eligible %v, want the runtime that has an exec at CC1", ids(got))
	}
	d.orgBarrier = types.CC3
	if got, _ := eligibleTargets([]poolTarget{krun}, d); len(got) != 0 {
		t.Errorf("org default CC3: eligible %v, want none", ids(got))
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
