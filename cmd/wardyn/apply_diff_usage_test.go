// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"testing"
)

// TestDiffUsageErrorsExitTwo: a mistake in how diff was given (an unknown flag, a missing -f, a stray
// argument) exits 2, never the 1 that means "a workload differs", and sends nothing.
func TestDiffUsageErrorsExitTwo(t *testing.T) {
	rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){})
	good := writeTemplateFile(t, "w.yaml", webYAML)
	for name, args := range map[string][]string{
		"diff unknown flag":   {"diff", "-f", good, "--bogus"},
		"diff no file":        {"diff"},
		"diff stray argument": {"diff", "-f", good, "extra"},
	} {
		if _, err := rig.run(t, args...); err == nil || exitCodeFor(err) != 2 {
			t.Errorf("%s = %v (exit %d), want exit 2", name, err, exitCodeFor(err))
		}
	}
	for key, bodies := range rig.bodies {
		t.Errorf("%s was requested: %q", key, bodies)
	}
}
