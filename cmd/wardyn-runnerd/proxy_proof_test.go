// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"runtime"
	"testing"
)

// TestProofPlatform: a proxy image is proven for the platform its sidecars are pulled on, which is the sandbox node's
// (--arch) or the Docker engine's, never this process's own architecture.
func TestProofPlatform(t *testing.T) {
	old := engineArch
	t.Cleanup(func() { engineArch = old })
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	engineArch = func(context.Context) string { return other }
	if got := proofPlatform(context.Background(), ""); got != "linux/"+other {
		t.Errorf("engine on %s, runner on %s: platform %q", other, runtime.GOARCH, got)
	}
	if got := proofPlatform(context.Background(), "s390x"); got != "linux/s390x" {
		t.Errorf("a pinned node arch: platform %q, want linux/s390x", got)
	}
	engineArch = func(context.Context) string { return "" }
	if got := proofPlatform(context.Background(), ""); got != "" {
		t.Errorf("an engine that cannot say its architecture: platform %q, want none", got)
	}
}
