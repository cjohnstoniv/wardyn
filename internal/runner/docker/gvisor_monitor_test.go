// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run that asks for gVisor runtime monitoring runs on runsc-trace by its exact name and is refused when that
// runtime is absent, or when its class is not CC2; it never falls back to an untraced runsc. A run that does not ask
// resolves exactly as before, a registered runsc-trace beside runsc notwithstanding.
func TestResolveSpecRuntime_TracedRuntimeOrRefused(t *testing.T) {
	pinRunscKVM := map[types.ConfinementClass]string{types.CC2: "runsc-kvm"}
	for name, tc := range map[string]struct {
		runtimes []string
		class    types.ConfinementClass
		monitor  bool
		pins     map[types.ConfinementClass]string
		want     string // "" when refused
	}{
		"monitored, traced runtime registered":      {[]string{"runsc", "runsc-trace"}, types.CC2, true, nil, "runsc-trace"},
		"monitored, traced runtime wins over a pin": {[]string{"runsc-kvm", "runsc-trace"}, types.CC2, true, pinRunscKVM, "runsc-trace"},
		"monitored, only plain runsc":               {[]string{"runsc"}, types.CC2, true, nil, ""},
		"monitored, a lookalike name is not it":     {[]string{"runsc", "runsc-tracer"}, types.CC2, true, nil, ""},
		"monitored CC1":                             {[]string{"runsc", "runsc-trace"}, types.CC1, true, nil, ""},
		"monitored CC3":                             {[]string{"kata", "runsc-trace"}, types.CC3, true, nil, ""},
		"unmonitored CC2 keeps runsc":               {[]string{"runsc", "runsc-trace"}, types.CC2, false, nil, "runsc"},
		"unmonitored CC1 keeps the default":         {[]string{"runsc", "runsc-trace"}, types.CC1, false, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			spec := runner.SandboxSpec{ConfinementClass: tc.class, GvisorMonitor: tc.monitor}
			got, err := resolveSpecRuntime(spec, infoWithRuntimes(tc.runtimes...), tc.pins)
			refused := tc.monitor && tc.want == ""
			if refused {
				if err == nil || !errors.Is(err, runner.ErrGvisorMonitorUnavailable) || !errors.Is(err, errRuntimeUnavailable) {
					t.Fatalf("want a refusal naming ErrGvisorMonitorUnavailable and errRuntimeUnavailable, got %q, %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The substrate advertises gVisor runtime monitoring only while runsc-trace is registered, so the orchestrator
// refuses a monitored run on any other Docker host before it creates anything.
func TestHasTracedRuntime(t *testing.T) {
	if !hasTracedRuntime(infoWithRuntimes("runsc", "runsc-trace")) {
		t.Error("runsc-trace registered, not advertised")
	}
	for _, rts := range [][]string{{"runsc"}, {"runsc-tracer"}, nil} {
		if hasTracedRuntime(infoWithRuntimes(rts...)) {
			t.Errorf("%v: advertised without runsc-trace", rts)
		}
	}
}
