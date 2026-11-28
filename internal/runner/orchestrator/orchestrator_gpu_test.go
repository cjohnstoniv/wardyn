// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gpuSubstrate is fakeSubstrate reporting the GPU kinds its classes hand in.
type gpuSubstrate struct {
	*fakeSubstrate
	gpu map[types.ConfinementClass][]types.GPUKind
}

func (g *gpuSubstrate) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	cs, err := g.fakeSubstrate.Classes(ctx)
	cs.GPU = g.gpu
	return cs, err
}

// TestExecutorFacts_GPUIsTheExecutorsOwn pins the per-target GPU: each executor's facts carry its own substrate's
// kinds and never another's, so a pool admits a GPU run only on a member that hands the kind in.
func TestExecutorFacts_GPUIsTheExecutorsOwn(t *testing.T) {
	plain := &gpuSubstrate{fakeSubstrate: &fakeSubstrate{name: "plain", classes: []types.ConfinementClass{types.CC1}}}
	gpu := &gpuSubstrate{
		fakeSubstrate: &fakeSubstrate{name: "gpu", classes: []types.ConfinementClass{types.CC1}},
		gpu:           map[types.ConfinementClass][]types.GPUKind{types.CC1: {types.GPUNvidia}},
	}
	o := New(plain, gpu)
	facts, ok := o.ExecutorFacts(context.Background(), "gpu")
	if !ok || !slices.Equal(facts.GPU[types.CC1], []types.GPUKind{types.GPUNvidia}) {
		t.Errorf("gpu executor facts = %+v (%v), want GPU[CC1] = [nvidia]", facts, ok)
	}
	facts, ok = o.ExecutorFacts(context.Background(), "plain")
	if !ok || len(facts.GPU) != 0 {
		t.Errorf("plain executor facts = %+v (%v), want no GPU: another executor's kinds never reach it", facts, ok)
	}
}
