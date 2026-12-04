// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// proofManifests is the registry read a content proof makes, swapped in tests. It reads anonymously: a runner has no
// registry credential, and reading a manifest adds none.
var proofManifests = func() runner.ManifestFetch {
	base, _ := http.DefaultTransport.(*http.Transport)
	return runner.RegistryManifests(imageadmit.NewRegistryClient(imageadmit.RegistryOptions{Base: base}))
}

// proofPlatform is the platform a sidecar is pulled on: linux on arch, the sandbox node's architecture on Kubernetes
// (--arch) and the Docker engine's otherwise, which is not this process's own (a Docker Desktop VM, an emulated
// engine). "" when it is not known, which proves an index only when every image it lists is the release's.
func proofPlatform(ctx context.Context, arch string) string {
	if arch == "" {
		arch = engineArch(ctx)
	}
	if arch == "" {
		return ""
	}
	return "linux/" + arch
}

// proveProxyImage proves image by content when that can still prove it (runner.ProxyImageNeedsContentProof): a mirror
// that pushed the release image again keeps its config digest, which this binary was stamped with. The registry read
// runs off the caller's path and again while the registry is unreachable; changed marks the caps unsent once it
// proved the image, so the next send names the settings the image loads. The proof, or the cause that stopped it, is
// logged (runner.StartProxyProof). arch is the sandbox node's architecture, "" for the Docker engine's.
func proveProxyImage(ctx context.Context, image, arch string, changed func()) {
	own := buildVersion()
	if !runner.ProxyImageNeedsContentProof(own, image) {
		return
	}
	go func() {
		runner.StartProxyProof(ctx, runner.ProxyProofWatch{Version: own, Image: image, Platform: proofPlatform(ctx, arch), Fetch: proofManifests(), OnProven: changed})
	}()
}
