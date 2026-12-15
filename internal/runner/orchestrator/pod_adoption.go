// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// podAdoption is the pod-adoption capability of the substrate that publishes one: the first local substrate to do
// so, never merged with another's, because a governed pod is held by the cluster its driver watches. Its RuntimeClass
// names are kept only for the classes routed to that substrate (the first local to list a class receives its runs,
// as substrateFor routes), so a class a Docker substrate takes has no entry for an adopted pod. The API reads that
// map's key set when a run is created (podAdoptionReady): a run of a class with no entry is refused there, rather than
// failing at its start. CC1's name is "" and its entry is present. Nil when no local substrate publishes one. A
// substrate that cannot report its classes publishes nothing, which fails closed.
func (o *Orchestrator) podAdoption(ctx context.Context, locals []substrate.Substrate) *runner.PodAdoptionSupport {
	routed := map[types.ConfinementClass]substrate.Substrate{}
	var support *runner.PodAdoptionSupport
	var owner substrate.Substrate
	for _, s := range locals {
		cs, err := o.classesFor(ctx, s)
		if err != nil {
			continue
		}
		for _, c := range cs.Classes {
			if _, ok := routed[c]; !ok {
				routed[c] = s
			}
		}
		if support == nil && cs.PodAdoption != nil {
			support, owner = cs.PodAdoption, s
		}
	}
	if support == nil {
		return nil
	}
	out := &runner.PodAdoptionSupport{
		Namespaces:        append([]runner.PodAdoptionNamespace(nil), support.Namespaces...),
		RuntimeClassNames: map[types.ConfinementClass]string{},
	}
	for c, name := range support.RuntimeClassNames {
		if routed[c] == owner {
			out.RuntimeClassNames[c] = name
		}
	}
	return out
}

// refuseUnadoptable refuses, before any create, a spec that carries PodAdoption on a substrate that publishes no pod
// adoption. Only the Kubernetes driver reads the field, so any other substrate would start an ordinary sandbox and
// leave the platform's gated pod unreleased. The API refuses such a run at its create from the aggregate capability;
// this is the backstop for a route that has drifted since (podAdoption skips a substrate whose classes cannot be read).
func (o *Orchestrator) refuseUnadoptable(ctx context.Context, sub substrate.Substrate, spec runner.SandboxSpec) error {
	if spec.PodAdoption == nil {
		return nil
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return fmt.Errorf("orchestrator: %s classes: %w", sub.Name(), err)
	}
	if cs.PodAdoption == nil {
		return fmt.Errorf("%w: %s publishes no pod adoption", runner.ErrExecutorUnavailable, sub.Name())
	}
	return nil
}
