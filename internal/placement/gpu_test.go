// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestLocalEligibilityRefusesAGPU: a plan that carries a GPU is never sent to a runner; the same plan with none passes.
func TestLocalEligibilityRefusesAGPU(t *testing.T) {
	plan := LocalPlan{Spec: runner.SandboxSpec{Resources: runner.Resources{GPU: types.GPUNvidia}}}
	if _, r := LocalEligibility(plan); r == nil || r.Reason != ReasonPlacementCapability || r.Field != "SandboxSpec.Resources.GPU" {
		t.Fatalf("LocalEligibility(GPU) = %v, want placement_capability at SandboxSpec.Resources.GPU", r)
	}
	plan.Spec.Resources.GPU = types.GPUNone
	if _, r := LocalEligibility(plan); r != nil {
		t.Fatalf("LocalEligibility(no GPU) = %v, want none", r)
	}
}
