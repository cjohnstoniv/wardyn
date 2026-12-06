// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// startProxyProof proves the proxy image this daemon starts local runs on is the release's, by the rules the release
// workflow's stamp allows (runner.ProveProxyImage): its tag, a stamped digest, or, for a mirror's copy pinned by
// digest that was pushed again, an image config this build was stamped with, read through the registry client and
// credentials image admission uses (WARDYN_REGISTRY_AUTH_FILE), or, for an Azure Container Registry the file has no
// entry for, the pod's workload identity (newProofRegistry). An ADO run's `az` sign-in asks the result
// (runner.ProxyImageLoads). A build with no stamp, and an image the stamp already proves, read no registry. The
// daemon cannot know which node pulls the image, so an index must list only the release's images. The first read runs
// off the boot path and an unreachable registry is read again; the log names the rule that proved the image or the
// cause that did not.
func startProxyProof(image string, getenv func(string) string) {
	if !runner.ProxyImageNeedsContentProof(version.String(), image) {
		return
	}
	reg, err := newProofRegistry(image, getenv)
	if err != nil {
		slog.Warn("wardynd: the proxy image is not proven to be this release's: its registry credentials are unusable", slog.String("image", image), slog.Any("error", err))
		return
	}
	go runner.StartProxyProof(context.Background(), runner.ProxyProofWatch{Version: version.String(), Image: image, Fetch: runner.RegistryManifests(reg)})
}
