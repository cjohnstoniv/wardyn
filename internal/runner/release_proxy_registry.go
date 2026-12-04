// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
)

// RegistryManifests is the ManifestFetch that reads through c, the registry client image admission reads with (its
// credentials, its guarded dials, its size bounds). It reads a manifest or index and never a layer or a config blob.
func RegistryManifests(c *imageadmit.RegistryClient) ManifestFetch {
	return func(ctx context.Context, repo, digest string) (ProxyManifest, error) {
		ref, err := imageadmit.ParseRef(repo + "@" + digest)
		if err != nil {
			return ProxyManifest{}, err
		}
		d, config, children, err := c.ImageConfigs(ctx, ref)
		out := ProxyManifest{Digest: d, Config: config}
		for _, c := range children {
			child := ProxyChild{Digest: c.Digest}
			if c.Platform != nil {
				child.OS, child.Arch = c.Platform.OS, c.Platform.Architecture
			}
			out.Children = append(out.Children, child)
		}
		return out, err
	}
}
