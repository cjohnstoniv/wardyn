// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"testing"
)

// A run under egress.tls.post_quantum: require starts only on a proxy image known to enforce it: one that cannot is
// refused before any pod, on a runner with no predicate too; this server's own driver trusts its image.
func TestCreateSandbox_PostQuantumRequireChecksImage(t *testing.T) {
	spec := testSandboxSpec()
	spec.ProxyConfig.TLSPostQuantum = "require"
	d, cs := newTestDriver(t, Config{ADOCLIProxyOK: func(string) bool { return false }})
	cs.ClearActions()
	if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, errPostQuantumProxyImage) {
		t.Fatalf("create = %v, want errPostQuantumProxyImage", err)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" {
			t.Errorf("the refused create made %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
	d, _ = newTestDriver(t, runnerModeConfig(Config{}))
	if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, errPostQuantumProxyImage) {
		t.Fatalf("a runner with no predicate: create = %v, want errPostQuantumProxyImage", err)
	}
	if err := (&Driver{}).checkPostQuantumImage(true); err != nil {
		t.Fatalf("this server's own driver: %v", err)
	}
	if err := (&Driver{cfg: Config{RunnerID: "r"}}).checkPostQuantumImage(false); err != nil {
		t.Fatalf("report needs nothing of the image: %v", err)
	}
}
