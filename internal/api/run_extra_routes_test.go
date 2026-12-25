// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reserverRunner is the fake runner with the extra-route reserve: it answers routes and err, and records its calls.
type reserverRunner struct {
	*fakeRunner
	routes   []proxy.ExtraRoute
	err      error
	calls    int
	executor string
}

func (r *reserverRunner) ReserveExtraRoutes(_ context.Context, executor string, _ runner.SandboxSpec) ([]proxy.ExtraRoute, error) {
	r.calls++
	r.executor = executor
	return r.routes, r.err
}

var _ runner.ExtraRouteReserver = (*reserverRunner)(nil)

// extraRoutesSpec is a spec with a shared extra between two proxied ones, and the routes a reserve of it answers.
func extraRoutesSpec(runID uuid.UUID) (runner.SandboxSpec, []proxy.ExtraRoute) {
	return runner.SandboxSpec{
			RunID: runID,
			Containers: []runner.ExtraContainer{
				{Name: "db", Image: "postgres:16", Ports: []int{5432}, Network: types.ExtraNetworkProxied},
				{Name: "cache", Image: "redis:7", Ports: []int{6379}},
				{Name: "api", Image: "api:1", Ports: []int{8080, 9090}, Network: types.ExtraNetworkProxied},
			},
			ProxyConfig: runner.ProxyConfig{RunToken: "run-token"},
		}, []proxy.ExtraRoute{
			{Name: "db", Addr: "10.96.40.1", Ports: []int{5432}},
			{Name: "api", Addr: "10.96.40.2", Ports: []int{8080, 9090}},
		}
}

// extraRoutesFixture is a server over a store that keeps the run's proxy config, with rn as its runner.
func extraRoutesFixture(t *testing.T, rn runner.Runner) (*Server, *proxyConfigStore, *recRecorder, types.AgentRun) {
	t.Helper()
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunStarting)
	pcs := &proxyConfigStore{dispatchTestStore: st, sealed: map[uuid.UUID][]byte{}}
	srv.cfg.Store = pcs
	srv.cfg.RunConfigKey = make([]byte, kek.DEKSize)
	return srv, pcs, audit, run
}

func TestReserveExtraRoutesNoProxiedPasses(t *testing.T) {
	// A runner that reserves nothing is never asked: a run with no proxied extra needs no reserve.
	srv, pcs, _, run := extraRoutesFixture(t, &fakeRunner{})
	spec, _ := extraRoutesSpec(run.ID)
	spec.Containers = spec.Containers[1:2] // the shared extra alone
	stopped := false
	if !srv.reserveExtraRoutes(context.Background(), run, &spec, func() { stopped = true }) {
		t.Fatal("a run with no proxied extra was refused")
	}
	if stopped || pcs.State() != types.RunStarting || spec.ProxyConfig.ExtraRoutes != nil {
		t.Errorf("stopped %v, state %s, routes %v: a run with no proxied extra changes nothing", stopped, pcs.State(), spec.ProxyConfig.ExtraRoutes)
	}
	spec.Containers = nil
	if !srv.reserveExtraRoutes(context.Background(), run, &spec, func() { t.Error("stopped") }) {
		t.Fatal("a run with no extra was refused")
	}
}

// TestReserveExtraRoutesPinsBeforeStore: the config dispatch stores holds the routes, and its hash is the one of
// the config the runner builds from the same spec.
func TestReserveExtraRoutesPinsBeforeStore(t *testing.T) {
	spec, routes := extraRoutesSpec(uuid.Nil)
	rr := &reserverRunner{fakeRunner: &fakeRunner{}, routes: routes}
	srv, _, _, run := extraRoutesFixture(t, rr)
	run.RunnerPoolExecutor = "pool-a"
	spec.RunID = run.ID
	ctx := context.Background()
	if !srv.keepFinalWithMCPSandboxes(ctx, ctx, run, &spec, nil, nil, dispatchCeiling{}, types.SiteConfig{}, nil, func() { t.Error("the create lease was stopped") }) {
		t.Fatal("the run was failed")
	}
	if rr.calls != 1 || rr.executor != "pool-a" {
		t.Errorf("reserve calls %d for executor %q, want one for the run's pool executor", rr.calls, rr.executor)
	}
	if !slices.EqualFunc(spec.ProxyConfig.ExtraRoutes, routes, func(a, b proxy.ExtraRoute) bool {
		return a.Name == b.Name && a.Addr == b.Addr && slices.Equal(a.Ports, b.Ports)
	}) {
		t.Fatalf("spec routes %+v, want %+v", spec.ProxyConfig.ExtraRoutes, routes)
	}
	raw, err := srv.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored proxy.Config
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.ExtraRoutes) != 2 || stored.ExtraRoutes[0].Name != "db" || stored.ExtraRoutes[1].Addr != "10.96.40.2" {
		t.Fatalf("stored config's routes %+v, want the reserved ones", stored.ExtraRoutes)
	}
	handed, err := runner.BuildProxyConfig(run.ID, spec.ProxyConfig, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if proxy.ConfigSHA256(raw) != proxy.ConfigSHA256(handed) {
		t.Errorf("stored config hash %s, the runner's config hash %s: a live narrowing would read the run as behind", proxy.ConfigSHA256(raw), proxy.ConfigSHA256(handed))
	}
}

func TestReserveExtraRoutesFailsClosed(t *testing.T) {
	for name, c := range map[string]struct {
		plain  bool // the runner has no reserve
		routes func([]proxy.ExtraRoute) []proxy.ExtraRoute
		err    error
	}{
		"a runner without the reserve": {plain: true},
		"the reserve fails":            {err: errors.New("namespace not proven")},
		"no routes":                    {routes: func([]proxy.ExtraRoute) []proxy.ExtraRoute { return nil }},
		"one route short":              {routes: func(r []proxy.ExtraRoute) []proxy.ExtraRoute { return r[:1] }},
		"a wrong name": {routes: func(r []proxy.ExtraRoute) []proxy.ExtraRoute {
			r[1].Name = "cache"
			return r
		}},
		"the wrong order": {routes: func(r []proxy.ExtraRoute) []proxy.ExtraRoute { return []proxy.ExtraRoute{r[1], r[0]} }},
		"other ports": {routes: func(r []proxy.ExtraRoute) []proxy.ExtraRoute {
			r[1].Ports = []int{8080}
			return r
		}},
		"an extra route": {routes: func(r []proxy.ExtraRoute) []proxy.ExtraRoute {
			return append(r, proxy.ExtraRoute{Name: "more", Addr: "10.96.40.3", Ports: []int{8081}})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			spec, routes := extraRoutesSpec(uuid.Nil)
			if c.routes != nil {
				routes = c.routes(routes)
			}
			var rn runner.Runner = &fakeRunner{}
			if !c.plain {
				rn = &reserverRunner{fakeRunner: &fakeRunner{}, routes: routes, err: c.err}
			}
			srv, pcs, audit, run := extraRoutesFixture(t, rn)
			spec.RunID = run.ID
			stopped := 0
			if srv.reserveExtraRoutes(context.Background(), run, &spec, func() { stopped++ }) {
				t.Fatal("the reserve passed")
			}
			if stopped != 1 || pcs.State() != types.RunFailed {
				t.Errorf("lease stopped %d times, state %s: want the lease stopped once and the run failed", stopped, pcs.State())
			}
			if spec.ProxyConfig.ExtraRoutes != nil {
				t.Errorf("a failed reserve pinned routes %+v", spec.ProxyConfig.ExtraRoutes)
			}
			ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure")
			if ev == nil {
				t.Fatal("no run.create failure row")
			}
			var data map[string]any
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data["error"] != extraRoutesNotPrepared || data["reason"] != "sandbox_create" || data["step"] != auditStepReserveExtraRoutes {
				t.Errorf("row %s, want the sentence, reason sandbox_create and the step", ev.Data)
			}
			if _, err := srv.loadRunProxyConfig(context.Background(), run.ID); err == nil {
				t.Error("a failed reserve left a stored proxy config")
			}
		})
	}
}

// TestReserveExtraRoutesRefusesRegisteredRunner: a run placed on a registered runner never hosts a proxied extra, so
// the reserver is not asked and the run fails with its row.
func TestReserveExtraRoutesRefusesRegisteredRunner(t *testing.T) {
	spec, routes := extraRoutesSpec(uuid.Nil)
	rr := &reserverRunner{fakeRunner: &fakeRunner{}, routes: routes}
	srv, pcs, audit, run := extraRoutesFixture(t, rr)
	id := uuid.New()
	run.RunnerID = &id
	spec.RunID = run.ID
	stopped := 0
	if srv.reserveExtraRoutes(context.Background(), run, &spec, func() { stopped++ }) {
		t.Fatal("the reserve passed for a run on a registered runner")
	}
	if rr.calls != 0 {
		t.Errorf("the reserver was called %d times, want none", rr.calls)
	}
	if stopped != 1 || pcs.State() != types.RunFailed || spec.ProxyConfig.ExtraRoutes != nil {
		t.Errorf("lease stopped %d times, state %s, routes %v: want the lease stopped once, the run failed and no routes pinned", stopped, pcs.State(), spec.ProxyConfig.ExtraRoutes)
	}
	ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure")
	if ev == nil {
		t.Fatal("no run.create failure row")
	}
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["error"] != extraRoutesNotPrepared || data["reason"] != "sandbox_create" || data["step"] != auditStepReserveExtraRoutes {
		t.Errorf("row %s, want the sentence, reason sandbox_create and the step", ev.Data)
	}
}
