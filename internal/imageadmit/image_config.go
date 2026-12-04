// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import "context"

// attestationReferenceType is the annotation key of an index entry that holds an attestation, not an image.
const attestationReferenceType = "vnd.docker.reference.type"

// ImageConfigs reads the manifest or index ref names (by its digest) and returns what content proof needs of it,
// without reading a layer or the config blob: for an image manifest, config is the digest of its config; for an
// index, children are the entries (digest and platform) for the image manifests it lists, an attestation entry left out.
// digest is the one
// the bytes hash to, which Manifest checks against a digest ref.
func (c *RegistryClient) ImageConfigs(ctx context.Context, ref Ref) (digest, config string, children []Descriptor, err error) {
	m, err := c.Manifest(ctx, ref)
	if err != nil {
		return "", "", nil, err
	}
	if m.Config.Digest != "" {
		return m.Digest, m.Config.Digest, nil, nil
	}
	for _, d := range m.Manifests {
		if _, att := d.Annotations[attestationReferenceType]; !att {
			children = append(children, d)
		}
	}
	return m.Digest, "", children, nil
}
