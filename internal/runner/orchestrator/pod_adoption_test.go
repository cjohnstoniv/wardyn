// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoptingFake is a fakeSubstrate that publishes a pod-adoption capability, or none.
type adoptingFake struct {
	*fakeSubstrate
	support *runner.PodAdoptionSupport
}

func (a *adoptingFake) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	cs, err := a.fakeSubstrate.Classes(ctx)
	cs.PodAdoption = a.support
	return cs, err
}

// TestOrchestratorPodAdoptionFromControlPlaneOnly: two substrates, only the Kubernetes one publishes the capability,
// and the aggregate is that substrate's alone. Its RuntimeClass names are kept only for classes it receives runs of:
// CC2 is listed by the first substrate, so it is routed there and the Kubernetes substrate's name for it is dropped.
func TestOrchestratorPodAdoptionFromControlPlaneOnly(t *testing.T) {
	docker := &adoptingFake{fakeSubstrate: &fakeSubstrate{name: "docker", classes: []types.ConfinementClass{types.CC1, types.CC2}}}
	k8s := &adoptingFake{
		fakeSubstrate: &fakeSubstrate{name: "k8s", classes: []types.ConfinementClass{types.CC1, types.CC3}},
		support: &runner.PodAdoptionSupport{
			Namespaces:        []runner.PodAdoptionNamespace{{Name: "team-a", Ready: true}, {Name: "team-b", Refusal: "no policy"}},
			RuntimeClassNames: map[types.ConfinementClass]string{types.CC1: "", types.CC2: "gvisor", types.CC3: "kata"},
		},
	}
	caps, err := New(docker, k8s).Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.PodAdoption == nil {
		t.Fatal("the aggregate carries no pod adoption, want the Kubernetes substrate's")
	}
	if !reflect.DeepEqual(caps.PodAdoption.Namespaces, k8s.support.Namespaces) {
		t.Errorf("namespaces = %+v, want %+v", caps.PodAdoption.Namespaces, k8s.support.Namespaces)
	}
	// CC1 and CC2 go to docker, the first to list them; only CC3 is the Kubernetes substrate's.
	if want := map[types.ConfinementClass]string{types.CC3: "kata"}; !reflect.DeepEqual(caps.PodAdoption.RuntimeClassNames, want) {
		t.Errorf("runtime class names = %v, want %v", caps.PodAdoption.RuntimeClassNames, want)
	}
	none, err := New(docker).Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if none.PodAdoption != nil {
		t.Errorf("a deployment with no publishing substrate carries pod adoption %+v", none.PodAdoption)
	}
}

// TestOrchestratorRefusesAdoptedSpecWhereNoPodAdoption: a spec carrying PodAdoption is refused, before any create, on a
// substrate that publishes none (on every route), and created on one that does.
func TestOrchestratorRefusesAdoptedSpecWhereNoPodAdoption(t *testing.T) {
	plain := &adoptingFake{fakeSubstrate: &fakeSubstrate{name: "docker", classes: []types.ConfinementClass{types.CC1, types.CC2}}}
	adopting := &adoptingFake{
		fakeSubstrate: &fakeSubstrate{name: "k8s", classes: []types.ConfinementClass{types.CC1, types.CC3}},
		support:       &runner.PodAdoptionSupport{Namespaces: []runner.PodAdoptionNamespace{{Name: "team-a", Ready: true}}},
	}
	o := New(plain, adopting)
	ctx := context.Background()
	adopted := func(class types.ConfinementClass) runner.SandboxSpec {
		spec := specFor(class)
		spec.PodAdoption = &runner.PodAdoption{}
		return spec
	}
	if _, err := o.CreateSandboxOn(ctx, "docker", adopted(types.CC2)); !errors.Is(err, runner.ErrExecutorUnavailable) {
		t.Fatalf("an executor without pod adoption: %v, want ErrExecutorUnavailable", err)
	}
	// CC2 routes to the first substrate that lists it, which publishes no pod adoption.
	if _, err := o.CreateSandbox(ctx, adopted(types.CC2)); !errors.Is(err, runner.ErrExecutorUnavailable) {
		t.Fatalf("a routed class without pod adoption: %v, want ErrExecutorUnavailable", err)
	}
	if len(plain.created) != 0 {
		t.Fatalf("a refused create reached the substrate: %d", len(plain.created))
	}
	// Without the field nothing changes; with it, a substrate that publishes pod adoption creates it.
	if _, err := o.CreateSandboxOn(ctx, "docker", specFor(types.CC2)); err != nil || len(plain.created) != 1 {
		t.Fatalf("plain create on docker: err=%v created=%d", err, len(plain.created))
	}
	if _, err := o.CreateSandboxOn(ctx, "k8s", adopted(types.CC3)); err != nil || len(adopting.created) != 1 {
		t.Fatalf("adopted create on k8s: err=%v created=%d", err, len(adopting.created))
	}
}
