// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run with inputs is placed by capability: Docker and Kubernetes substrates on this server stage them, a pool is
// judged candidate by candidate by placement (run_inputs_placement_test.go), and any other or unknown substrate is
// refused. The gate covers an explicit choice and an implicit one.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// k8sNamed is a runner that calls itself the Kubernetes one.
type k8sNamed struct{ *fakeRunner }

func (k8sNamed) Name() string { return "k8s" }

// dockerNamed is a runner that calls itself the Docker one.
type dockerNamed struct{ *fakeRunner }

func (dockerNamed) Name() string { return "docker" }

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
		"a runner named k8s":              {k8sNamed{&fakeRunner{}}, runPlacement{}, ""},
		"an implicit route to k8s":        {routedTo{&fakeRunner{}, "k8s"}, runPlacement{}, ""},
		"an implicit route to docker":     {routedTo{&fakeRunner{}, "docker"}, runPlacement{}, ""},
		"an implicit route to localtmux":  {routedTo{&fakeRunner{}, "localtmux"}, runPlacement{}, reasonRunInputsSubstrate},
		"a substrate that names nothing":  {routedTo{&fakeRunner{}, "x"}, runPlacement{}, reasonRunInputsSubstrate},
		"a runner named docker":           {dockerNamed{&fakeRunner{}}, runPlacement{}, ""},
		"a runner with an unknown name":   {&fakeRunner{}, runPlacement{}, reasonRunInputsSubstrate},
		"an implicit route to an unknown": {routedTo{&fakeRunner{}, "mystery"}, runPlacement{}, reasonRunInputsSubstrate},
		"a pool with an unknown executor": {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}, poolTarget{id: "b", executor: "mystery"}), ""},
		"a pool with a k8s target":        {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}, poolTarget{id: "b", executor: "k8s"}), ""},
		"a pool with a registered runner": {&fakeRunner{}, pool(poolTarget{id: "a", executor: "docker"}, poolTarget{id: "b", runnerID: &reg}), ""},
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

// byExecutor names the substrate an executor is, the default for none named, or an error.
type byExecutor struct {
	*fakeRunner
	def  string
	pins map[string]string
	err  error
}

func (r byExecutor) SubstrateNameFor(_ context.Context, executor string, _ types.ConfinementClass) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	if executor == "" {
		return r.def, nil
	}
	name, ok := r.pins[executor]
	if !ok {
		return "", errors.New("not an executor of this deployment")
	}
	return name, nil
}

// Staging is judged on the substrate the run is really on: an answer that cannot be had refuses, and a pool's pinned
// executor decides over the deployment's aggregate resolution, in both directions.
func TestSubstrateStagesInputs_UnknownRefusesAndPinnedExecutorDecides(t *testing.T) {
	for name, tc := range map[string]struct {
		r        runner.Runner
		executor string
		want     bool
	}{
		"the namer fails":                           {byExecutor{&fakeRunner{}, "docker", nil, errors.New("probe failed")}, "", false},
		"the namer fails for a pinned executor":     {byExecutor{&fakeRunner{}, "docker", map[string]string{"x": "docker"}, errors.New("probe failed")}, "x", false},
		"the namer names nothing":                   {byExecutor{&fakeRunner{}, "", nil, nil}, "", false},
		"an executor of this deployment is unknown": {byExecutor{&fakeRunner{}, "docker", map[string]string{}, nil}, "missing", false},
		"aggregate k8s, pinned docker":              {byExecutor{&fakeRunner{}, "k8s", map[string]string{"d": "docker"}, nil}, "d", true},
		"aggregate docker, pinned k8s":              {byExecutor{&fakeRunner{}, "docker", map[string]string{"k": "k8s"}, nil}, "k", true},
		"aggregate docker, pinned to an unlisted":   {byExecutor{&fakeRunner{}, "docker", map[string]string{"u": "localtmux"}, nil}, "u", false},
		"aggregate docker, nothing pinned":          {byExecutor{&fakeRunner{}, "docker", nil, nil}, "", true},
		"a name that is not an allowed substrate":   {byExecutor{&fakeRunner{}, "mystery", nil, nil}, "", false},
		"a plain runner of unknown name":            {&fakeRunner{}, "", false},
		"a plain runner named docker":               {dockerNamed{&fakeRunner{}}, "", true},
		"no runner at all":                          {nil, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.srv.cfg.Runner = tc.r
			if got := h.srv.substrateStagesInputs(context.Background(), tc.executor, types.CC2); got != tc.want {
				t.Errorf("substrateStagesInputs = %v, want %v", got, tc.want)
			}
		})
	}
	h := newHarness(t)
	h.srv.cfg.Runner = byExecutor{&fakeRunner{}, "docker", nil, errors.New("probe failed")}
	if got := h.srv.runInputsPlacementRefusal(context.Background(), types.CC2, runPlacement{}); got == nil || got.body.Reason != reasonRunInputsSubstrate {
		t.Errorf("the create gate with an unavailable answer = %+v, want a refusal", got)
	}
}

func TestCanonicalInputTarget(t *testing.T) {
	id := uuid.NewString()
	for in, want := range map[string]string{
		id: id, strings.ToUpper(id): id, "urn:uuid:" + id: id, "": invalidInputTarget, "../etc/passwd": invalidInputTarget,
		"<script>": invalidInputTarget, id + "x": invalidInputTarget,
	} {
		if got := canonicalInputTarget(in); got != want {
			t.Errorf("canonicalInputTarget(%q) = %q, want %q", in, got, want)
		}
	}
}
