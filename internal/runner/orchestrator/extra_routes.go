// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
)

var _ runner.ExtraRouteReserver = (*Orchestrator)(nil)

// ReserveExtraRoutes forwards to the substrate the run's sandbox is placed on: the pool executor it was admitted
// against, else the one substrateFor routes the class to. A run placed on a registered runner never hosts a
// proxied extra.
func (o *Orchestrator) ReserveExtraRoutes(ctx context.Context, executor string, spec runner.SandboxSpec) ([]proxy.ExtraRoute, error) {
	if spec.RunnerID != "" {
		return nil, runner.ErrExtraContainersUnsupported
	}
	var s substrate.Substrate
	if executor != "" {
		var ok bool
		if s, ok = o.local(executor); !ok {
			return nil, fmt.Errorf("%w: %q is not an executor of this deployment", runner.ErrExecutorUnavailable, executor)
		}
	} else {
		var err error
		if s, err = o.substrateFor(ctx, spec.ConfinementClass); err != nil {
			return nil, err
		}
	}
	rr, ok := s.(runner.ExtraRouteReserver)
	if !ok {
		return nil, fmt.Errorf("orchestrator: %s runs no proxied extra containers", s.Name())
	}
	return rr.ReserveExtraRoutes(ctx, executor, spec)
}
