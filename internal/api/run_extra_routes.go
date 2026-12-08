// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// extraRoutesNotPrepared is the sentence of a run whose proxied extra containers' routes could not be reserved.
const extraRoutesNotPrepared = "This run's proxied extra containers could not be prepared, so the run didn't start."

// reserveExtraRoutes pins the run's proxied extras' routes into its proxy config before the config is stored, so the
// stored config holds every route its proxy enforces. A run with none passes. false: the run failed, with its row.
func (s *Server) reserveExtraRoutes(ctx context.Context, run types.AgentRun, spec *runner.SandboxSpec, stopCreateLease func()) bool {
	var proxied []runner.ExtraContainer
	for _, c := range spec.Containers {
		if c.Proxied() {
			proxied = append(proxied, c)
		}
	}
	if len(proxied) == 0 {
		return true
	}
	var routes []proxy.ExtraRoute
	var err error
	if run.RunnerID != nil { // placed on a registered runner: it never hosts a proxied extra
		err = runner.ErrExtraContainersUnsupported
	} else if rr, ok := s.cfg.Runner.(runner.ExtraRouteReserver); !ok {
		err = errors.New("the runner reserves no extra container routes")
	} else if routes, err = rr.ReserveExtraRoutes(ctx, run.RunnerPoolExecutor, *spec); err == nil && !extraRoutesMatch(proxied, routes) {
		err = errors.New("the reserved routes do not match the run's proxied extra containers")
	}
	if err != nil {
		stopCreateLease()
		s.failAndRevoke(ctx, run.ID, types.RunStarting, extraRoutesNotPrepared)
		slog.ErrorContext(ctx, "wardynd: a run's proxied extra containers' routes could not be reserved", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
			mustJSON(map[string]any{"error": extraRoutesNotPrepared, "reason": "sandbox_create", "step": auditStepReserveExtraRoutes})))
		return false
	}
	spec.ProxyConfig.ExtraRoutes = routes
	return true
}

// extraRoutesMatch reports whether routes are the proxied extras' routes one for one: the same names and ports, in order.
func extraRoutesMatch(proxied []runner.ExtraContainer, routes []proxy.ExtraRoute) bool {
	if len(routes) != len(proxied) {
		return false
	}
	for i, c := range proxied {
		if routes[i].Name != c.Name || !slices.Equal(routes[i].Ports, c.Ports) {
			return false
		}
	}
	return true
}
