// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reserveSubstrate is a fakeSubstrate that reserves extra routes and records what reaches it.
type reserveSubstrate struct {
	*fakeSubstrate
	executors []string
}

func (r *reserveSubstrate) ReserveExtraRoutes(_ context.Context, executor string, spec runner.SandboxSpec) ([]proxy.ExtraRoute, error) {
	r.executors = append(r.executors, executor)
	return []proxy.ExtraRoute{{Name: r.name, Addr: "10.96.0.9", Ports: []int{8080}}}, nil
}

// TestReserveExtraRoutesRoutes: a pooled run's reserve reaches the executor it was admitted against, any other the
// substrate its class routes to; a registered runner never hosts a proxied extra; a substrate that reserves none
// is an error that names it.
func TestReserveExtraRoutesRoutes(t *testing.T) {
	ctx := context.Background()
	first := &reserveSubstrate{fakeSubstrate: &fakeSubstrate{name: "first", classes: []types.ConfinementClass{types.CC1}}}
	second := &reserveSubstrate{fakeSubstrate: &fakeSubstrate{name: "second", classes: []types.ConfinementClass{types.CC1, types.CC2}}}
	plain := &fakeSubstrate{name: "plain", classes: []types.ConfinementClass{types.CC3}}
	o := New(first, second, plain)
	spec := runner.SandboxSpec{ConfinementClass: types.CC1}

	routes, err := o.ReserveExtraRoutes(ctx, "second", spec)
	if err != nil || len(routes) != 1 || routes[0].Name != "second" || len(second.executors) != 1 || len(first.executors) != 0 {
		t.Fatalf("executor second: routes %+v, err %v, first %v, second %v", routes, err, first.executors, second.executors)
	}
	if routes, err = o.ReserveExtraRoutes(ctx, "", spec); err != nil || len(routes) != 1 || routes[0].Name != "first" || len(first.executors) != 1 {
		t.Fatalf("class CC1: routes %+v, err %v, first %v", routes, err, first.executors)
	}
	if _, err = o.ReserveExtraRoutes(ctx, "third", spec); !errors.Is(err, runner.ErrExecutorUnavailable) {
		t.Errorf("an unknown executor: %v, want ErrExecutorUnavailable", err)
	}
	if _, err = o.ReserveExtraRoutes(ctx, "", runner.SandboxSpec{RunnerID: "r1", ConfinementClass: types.CC1}); !errors.Is(err, runner.ErrExtraContainersUnsupported) {
		t.Errorf("a registered runner: %v, want ErrExtraContainersUnsupported", err)
	}
	if len(first.executors) != 1 || len(second.executors) != 1 {
		t.Errorf("a refused reserve reached a substrate: first %v, second %v", first.executors, second.executors)
	}
	for _, executor := range []string{"", "plain"} {
		_, err = o.ReserveExtraRoutes(ctx, executor, runner.SandboxSpec{ConfinementClass: types.CC3})
		if err == nil || !strings.Contains(err.Error(), "plain") {
			t.Errorf("executor %q on a substrate that reserves none: %v, want an error naming it", executor, err)
		}
	}
}
