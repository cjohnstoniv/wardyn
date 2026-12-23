// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
)

// refuseUnfit is every refusal createOn and importOn make before a create: a held agent the substrate cannot hold,
// then a gVisor-monitored run it cannot trace, then a governed pod it cannot adopt.
func (o *Orchestrator) refuseUnfit(ctx context.Context, sub substrate.Substrate, spec runner.SandboxSpec) error {
	if err := o.refuseUngatable(ctx, sub, spec); err != nil {
		return err
	}
	if err := o.refuseUnmonitored(ctx, sub, spec); err != nil {
		return err
	}
	return o.refuseUnadoptable(ctx, sub, spec)
}

// refuseUnmonitored refuses, before any create, a spec that asks for gVisor runtime monitoring on a substrate
// that does not advertise it, so a Kubernetes substrate or an older runner, which would drop the field, never
// starts the run untraced.
func (o *Orchestrator) refuseUnmonitored(ctx context.Context, sub substrate.Substrate, spec runner.SandboxSpec) error {
	if !spec.GvisorMonitor {
		return nil
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return fmt.Errorf("orchestrator: %s classes: %w", sub.Name(), err)
	}
	if !cs.GvisorMonitor {
		return fmt.Errorf("%w: %s", runner.ErrGvisorMonitorUnavailable, sub.Name())
	}
	return nil
}
