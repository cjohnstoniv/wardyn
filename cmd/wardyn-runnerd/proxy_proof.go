// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// registryAuthFileEnv names a Docker config.json-shaped file of registry credentials, the same setting wardynd's image
// admission reads. A runner uses it for one thing, reading the proxy image's manifests to prove it (never a layer, and
// never the engine's pulls, which keep the engine's own login). Unset, those reads are anonymous. A file, never a value;
// credential helpers are not run. The registry client sends a credential only to the registry host it is configured for
// and asks its token for pull on that repository alone; nothing of the file is logged.
const registryAuthFileEnv = "WARDYN_REGISTRY_AUTH_FILE"

// proofAuth is where the proof's registry reads find credentials: the file registryAuthFileEnv names, else none. A file
// that cannot be read or names a credential helper is reported once, without its content, and its reads fail.
func proofAuth(getenv func(string) string) *imageadmit.AuthFile {
	auth := imageadmit.NewAuthFile(getenv(registryAuthFileEnv))
	if err := auth.Validate(); err != nil {
		slog.Warn("this runner cannot read the registry credentials it was given, so it cannot prove a proxy image on a registry that needs a login",
			"setting", registryAuthFileEnv, "error", err)
	}
	return auth
}

// proofManifests is the registry read a content proof makes, swapped in tests.
var proofManifests = func() runner.ManifestFetch {
	base, _ := http.DefaultTransport.(*http.Transport)
	return runner.RegistryManifests(imageadmit.NewRegistryClient(imageadmit.RegistryOptions{Base: base, Auth: proofAuth(os.Getenv)}))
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

// proxyProver is the one proof of the proxy image in flight: moving the runner to another image ends the earlier
// image's reads (runner.ProxyProver).
var proxyProver runner.ProxyProver

// proofNeeded and proofProve are swapped in tests: whether a registry read can still prove image, and the judgement the
// read feeds (nil is runner.ProveProxyImage).
var (
	proofNeeded = runner.ProxyImageNeedsContentProof
	proofProve  func(ctx context.Context, v, image, platform string, fetch runner.ManifestFetch) (runner.ProxyProof, error)
	proofRetry  time.Duration // the first wait between reads of an unreachable registry; 0 is the runner's default
)

// proveProxyImage is called for every image the runner comes to use, so the proof of an earlier image never outlives it.
// It ends the proof in flight first. Then, when content can still prove image (runner.ProxyImageNeedsContentProof: a
// mirror that pushed the release image again keeps its config digest, which this binary was stamped with), it starts one:
// the registry read runs off the caller's path and again while the registry is unreachable, until ctx (the runner's
// lifetime) ends or the runner moves to another image; changed marks the caps unsent once it proved the image still in
// use, so the next send names the settings the image loads. An empty reference, the release's tag, a stamped digest and
// an image already proven need no proof and leave none running. The proof, or the cause that stopped it, is logged
// (runner.StartProxyProof). arch is the sandbox node's architecture, "" for the Docker engine's.
func proveProxyImage(ctx context.Context, image, arch string, changed func()) {
	own := buildVersion()
	if !proofNeeded(own, image) {
		proxyProver.Stop()
		return
	}
	proxyProver.Start(ctx, runner.ProxyProofWatch{Version: own, Image: image, Platform: proofPlatform(ctx, arch), Fetch: proofManifests(), OnProven: changed, Prove: proofProve, Retry: proofRetry})
}

// proxyImageSetter wraps the driver's set of the sidecar image so that a change also sends the caps again: watch
// takes the hook that marks them unsent (runtimeExtras.netPolWatch), apply is the set followOrgProxyImage calls.
// A change made before the hook is known is sent with the first caps. The change also proves the new image by content
// when it can (proveProxyImage), for as long as ctx, the runner's lifetime, lasts.
func proxyImageSetter(ctx context.Context, set func(string)) (watch func(func()), apply func(string)) {
	var changed func()
	return func(f func()) { changed = f }, func(image string) {
		set(image)
		proveProxyImage(ctx, image, "", func() {
			if changed != nil {
				changed()
			}
		})
		if changed != nil {
			changed()
		}
	}
}
