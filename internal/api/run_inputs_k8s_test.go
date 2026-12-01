// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run with inputs is refused where the server cannot stage them yet: the Kubernetes substrate (its runner takes one
// exec per sandbox) and a registered runner. The refusal covers an explicit choice, an implicit one and a pool.

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// k8sNamed is a runner that calls itself the Kubernetes one.
type k8sNamed struct{ *fakeRunner }

func (k8sNamed) Name() string { return "k8s" }

// routedTo is an orchestrator-like runner that routes every class to substrate.
type routedTo struct {
	*fakeRunner
	substrate string
}

func (r routedTo) SubstrateNameFor(context.Context, string, types.ConfinementClass) (string, error) {
	return r.substrate, nil
}

func TestRunInputsPlacementRefusal(t *testing.T) {
	reg := uuid.New()
	pool := func(ts ...poolTarget) runPlacement {
		for i := range ts {
			ts[i].facts = runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3}}
		}
		return runPlacement{pooled: true, eligible: ts}
	}
	for name, tc := range map[string]struct {
		runner runner.Runner
		place  runPlacement
		want   string
	}{
		"a runner named k8s":              {k8sNamed{&fakeRunner{}}, runPlacement{}, reasonRunInputsSubstrate},
		"an implicit route to k8s":        {routedTo{&fakeRunner{}, "k8s"}, runPlacement{}, reasonRunInputsSubstrate},
		"an implicit route to docker":     {routedTo{&fakeRunner{}, "docker"}, runPlacement{}, ""},
		"the fake docker runner":          {&fakeRunner{}, runPlacement{}, ""},
		"a pool with a k8s target":        {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}, poolTarget{id: "b", executor: "k8s"}), reasonRunInputsSubstrate},
		"a pool with a registered runner": {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}, poolTarget{id: "b", runnerID: &reg}), reasonRunInputUnsupported},
		"a pool of docker only":           {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}), ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.srv.cfg.Runner = tc.runner
			got := h.srv.runInputsPlacementRefusal(context.Background(), types.CC2, tc.place)
			switch {
			case tc.want == "" && got != nil:
				t.Errorf("refused: %+v", got)
			case tc.want != "" && (got == nil || got.body.Reason != tc.want || got.status != http.StatusUnprocessableEntity):
				t.Errorf("refusal = %+v, want 422 %s", got, tc.want)
			}
		})
	}
}
