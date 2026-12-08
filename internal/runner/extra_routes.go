// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

// ExtraRouteReserver is an OPTIONAL Runner capability: before the run's proxy config is stored, make the objects a
// run's proxied extra containers are reached through, and return their routes, one per proxied extra in
// spec.Containers order. executor is the pool executor the run was admitted against, "" for none. It creates no
// pod. A run's teardown removes what it made.
type ExtraRouteReserver interface {
	ReserveExtraRoutes(ctx context.Context, executor string, spec SandboxSpec) ([]proxy.ExtraRoute, error)
}
