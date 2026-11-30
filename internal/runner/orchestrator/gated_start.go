// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
)

var _ runner.GateReleaser = (*Orchestrator)(nil)

// refuseUngatable refuses, before any create, a spec that holds its agent for a substrate that cannot. The
// classes are the cached ones the route was chosen by, so this makes no extra probe.
func (o *Orchestrator) refuseUngatable(ctx context.Context, sub substrate.Substrate, spec runner.SandboxSpec) error {
	if !spec.GateAgent {
		return nil
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return fmt.Errorf("orchestrator: %s classes: %w", sub.Name(), err)
	}
	if !cs.GatedStart {
		return fmt.Errorf("%w: %s", runner.ErrGatedStartUnsupported, sub.Name())
	}
	return nil
}

// gateReleaserFor is the substrate that holds ref, as a runner.GateReleaser.
func (o *Orchestrator) gateReleaserFor(ctx context.Context, ref string) (runner.GateReleaser, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	g, ok := s.(runner.GateReleaser)
	if !ok {
		return nil, fmt.Errorf("%w: %s cannot release a held sandbox", runner.ErrGatedStartUnsupported, s.Name())
	}
	return g, nil
}

// ReleaseGate forwards the release to the substrate that holds rel.Ref (runner.GateReleaser). Its answer,
// ErrGateNotReleased or any other error, is returned unchanged.
func (o *Orchestrator) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	g, err := o.gateReleaserFor(ctx, rel.Ref)
	if err != nil {
		return err
	}
	return g.ReleaseGate(ctx, rel)
}

// AwaitGatedStart forwards the wait to the substrate that holds rel.Ref (runner.GateReleaser).
func (o *Orchestrator) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, onWaiting func(detail string)) (*runner.SandboxWhere, error) {
	g, err := o.gateReleaserFor(ctx, rel.Ref)
	if err != nil {
		return nil, err
	}
	return g.AwaitGatedStart(ctx, rel, onWaiting)
}
