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
		shape, err := c.ImageConfigs(ctx, ref)
		if err != nil {
			return ProxyManifest{}, err
		}
		return ProxyManifestOf(shape), nil
	}
}

// ProxyManifestOf is shape as ProveProxyImage reads it; every index entry is kept, attestations marked, none dropped.
func ProxyManifestOf(shape imageadmit.ImageShape) ProxyManifest {
	out := ProxyManifest{Digest: shape.Digest, Config: shape.Config}
	for _, e := range shape.Entries {
		out.Children = append(out.Children, ProxyChild{Digest: e.Digest, OS: e.OS, Arch: e.Arch, Variant: e.Variant, Image: e.Image, Attestation: e.Attestation})
	}
	return out
}
