// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker || k8s

package conformance_test

import (
	"context"
	"os"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// requireStrongestClass fails the leg when WARDYN_TEST_REQUIRE_CLASS is set and
// is not the strongest class the daemon advertises. Every conformance case runs
// at the strongest class, so this is what makes the nightly gVisor leg run
// ManagedFiles, L0StructuralEgress and ExecStream under runsc — and go red, not
// quietly back to runc, on a runner where runsc did not register.
func requireStrongestClass(t *testing.T, r runner.Runner) {
	t.Helper()
	want := types.ConfinementClass(os.Getenv("WARDYN_TEST_REQUIRE_CLASS"))
	if want == "" {
		return
	}
	caps, err := r.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if n := len(caps.ConfinementClasses); n == 0 || caps.ConfinementClasses[n-1] != want {
		t.Fatalf("WARDYN_TEST_REQUIRE_CLASS=%s but the strongest class this daemon advertises is not it (classes %v): is its runtime installed (registered with dockerd, or a RuntimeClass on the cluster)?",
			want, caps.ConfinementClasses)
	}
	t.Logf("WARDYN_TEST_REQUIRE_CLASS=%s: every conformance case below runs at %s", want, want)
}
