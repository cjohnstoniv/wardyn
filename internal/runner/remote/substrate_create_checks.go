// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// checkContainersAndGate refuses a create the runner's caps cannot serve: extra containers (or proxied ones) it
// does not offer, or a gated start it does not support.
func checkContainersAndGate(c runnerwire.Caps, spec runner.SandboxSpec) error {
	if len(spec.Containers) > 0 && !c.Support.ExtraContainers {
		return runner.ErrExtraContainersUnsupported
	}
	if slices.ContainsFunc(spec.Containers, runner.ExtraContainer.Proxied) {
		return runner.ErrExtraContainersUnsupported
	}
	if spec.GateAgent && !c.Support.GatedStart {
		return runner.ErrGatedStartUnsupported
	}
	return nil
}
