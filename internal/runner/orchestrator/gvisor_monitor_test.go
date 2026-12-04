// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tracingFake is a fakeSubstrate that says whether it runs a monitored spec under the traced gVisor runtime.
type tracingFake struct {
	*fakeSubstrate
	traces bool
}

func newTracingFake(name string, traces bool) *tracingFake {
	return &tracingFake{fakeSubstrate: &fakeSubstrate{name: name, classes: []types.ConfinementClass{types.CC1, types.CC2}, extras: true}, traces: traces}
}

func (f *tracingFake) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	cs, err := f.fakeSubstrate.Classes(ctx)
	cs.GvisorMonitor = f.traces
	return cs, err
}

func monitoredSpec() runner.SandboxSpec {
	spec := specFor(types.CC2)
	spec.GvisorMonitor = true
	return spec
}

// A monitored spec is created only on a substrate that advertises the traced runtime: a Kubernetes substrate or an
// older runner (neither advertises it) refuses before any create, on every route, and nothing takes its place.
func TestOrchestrator_GvisorMonitorRefusedWhereNotAdvertised(t *testing.T) {
	cannot, can := newTracingFake("first", false), newTracingFake("second", true)
	r := newTracingFake(substrate.RemotePrefix+"r1", false)
	r.refPrefix = substrate.RemotePrefix + "r1/"
	o := New(cannot, can)
	o.Add(r)
	ctx := context.Background()

	routes := map[string]func(runner.SandboxSpec) (runner.Sandbox, error){
		"an executor": func(s runner.SandboxSpec) (runner.Sandbox, error) { return o.CreateSandboxOn(ctx, "first", s) },
		"a runner": func(s runner.SandboxSpec) (runner.Sandbox, error) {
			s.RunnerID = "r1"
			return o.CreateSandbox(ctx, s)
		},
	}
	for name, create := range routes {
		if _, err := create(monitoredSpec()); !errors.Is(err, runner.ErrGvisorMonitorUnavailable) {
			t.Errorf("%s: %v, want ErrGvisorMonitorUnavailable", name, err)
		}
	}
	if len(cannot.created)+len(can.created)+len(r.created) != 0 {
		t.Fatalf("a refused create reached a substrate: first=%d second=%d runner=%d", len(cannot.created), len(can.created), len(r.created))
	}

	// Without the flag nothing changes; with it, a substrate that advertises the runtime creates it.
	if _, err := o.CreateSandboxOn(ctx, "first", specFor(types.CC2)); err != nil || len(cannot.created) != 1 {
		t.Fatalf("plain create on first: err=%v created=%d", err, len(cannot.created))
	}
	if _, err := o.CreateSandboxOn(ctx, "second", monitoredSpec()); err != nil || len(can.created) != 1 || !can.created[0].GvisorMonitor {
		t.Fatalf("monitored create on second: err=%v created=%d", err, len(can.created))
	}
}
