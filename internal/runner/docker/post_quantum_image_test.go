// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"testing"
)

// A run under egress.tls.post_quantum: require starts only on a proxy image known to enforce it, on create and on a
// revive's stored config.
func TestCreateSandbox_PostQuantumRequireChecksImage(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", ADOCLIProxyOK: func(string) bool { return false }})
	spec := testSpec()
	spec.ProxyConfig.TLSPostQuantum = "require"
	if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, errPostQuantumProxyImage) {
		t.Fatalf("create = %v, want errPostQuantumProxyImage", err)
	}
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Errorf("the refused create made %d containers and %d networks", len(f.containers), len(f.networks))
	}
	if n := proxyConfigNeeds([]byte(`{"tls_post_quantum":"require"}`)); !n.pqRequire {
		t.Fatal("a stored require config needs nothing of the image")
	}
	if n := proxyConfigNeeds([]byte(`{}`)); n.pqRequire {
		t.Fatal("a report config needs the enforcing image")
	}
}
