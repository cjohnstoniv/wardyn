// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"errors"
	"fmt"
)

// attestationReferenceType is the annotation key, and attestationManifest its value, of an index entry that holds
// an attestation about an image, not an image.
const (
	attestationReferenceType = "vnd.docker.reference.type"
	attestationManifest      = "attestation-manifest"
)

// ErrManifestShape is a manifest or index whose media type and fields do not agree, or are not ones this check reads.
var ErrManifestShape = errors.New("unsupported manifest shape")

// IndexEntry is one entry of an index. Attestation is true only for an entry positively recognised as not runnable:
// the attestation-manifest reference type on an entry whose platform is unknown/unknown. Every other entry can be
// pulled for the platform it names (none, if it names none).
type IndexEntry struct {
	Digest, OS, Arch, Variant string
	// Image is true when the entry's media type is an image manifest's; an entry of another type (an index, say) is not
	// something this check reads.
	Image       bool
	Attestation bool
}

// ImageShape is what content proof needs of a manifest or index: for an image manifest, Config is the digest of its
// config; for an index, Entries lists every entry of it, none left out.
type ImageShape struct {
	Digest, Config string
	Entries        []IndexEntry
}

func isIndexType(mt string) bool    { return mt == ociIndex || mt == dockerList }
func isManifestType(mt string) bool { return mt == ociManifest || mt == dockerManifest }

// ConfigShape reads m as exactly one of an image manifest or an index, by its media type and by the fields that
// type allows: a manifest names a config and no entries, an index names entries and no config or layers. The media
// type the body names and the one the registry answered with must agree. Anything else is ErrManifestShape, so an
// index cannot be read as an image by carrying a config, or an image as an index.
func ConfigShape(m *Manifest) (ImageShape, error) {
	if m.BodyMediaType != "" && m.ContentType != "" && m.BodyMediaType != m.ContentType {
		return ImageShape{}, fmt.Errorf("%w: the body says %s and the registry answered %s", ErrManifestShape, m.BodyMediaType, m.ContentType)
	}
	switch {
	case isManifestType(m.MediaType):
		if !sha256Re.MatchString(m.Config.Digest) || len(m.Manifests) != 0 {
			return ImageShape{}, fmt.Errorf("%w: %s needs a sha256 config and no entries", ErrManifestShape, m.MediaType)
		}
		return ImageShape{Digest: m.Digest, Config: m.Config.Digest}, nil
	case isIndexType(m.MediaType):
		if m.Config.Digest != "" || m.Config.MediaType != "" || len(m.Layers) != 0 {
			return ImageShape{}, fmt.Errorf("%w: %s names a config or layers", ErrManifestShape, m.MediaType)
		}
		out := ImageShape{Digest: m.Digest}
		for _, d := range m.Manifests {
			if !sha256Re.MatchString(d.Digest) {
				return ImageShape{}, fmt.Errorf("%w: an index entry has no sha256 digest", ErrManifestShape)
			}
			e := IndexEntry{Digest: d.Digest, Image: isManifestType(d.MediaType)}
			if d.Platform != nil {
				e.OS, e.Arch, e.Variant = d.Platform.OS, d.Platform.Architecture, d.Platform.Variant
			}
			e.Attestation = d.Annotations[attestationReferenceType] == attestationManifest && e.OS == "unknown" && e.Arch == "unknown"
			out.Entries = append(out.Entries, e)
		}
		return out, nil
	}
	return ImageShape{}, fmt.Errorf("%w: media type %q is neither an image manifest nor an index", ErrManifestShape, m.MediaType)
}

// ImageConfigs reads the manifest or index ref names (by its digest), without reading a layer or the config blob, and
// returns its ConfigShape. The digest is the one the bytes hash to, which Manifest checks against a digest ref.
func (c *RegistryClient) ImageConfigs(ctx context.Context, ref Ref) (ImageShape, error) {
	m, err := c.Manifest(ctx, ref)
	if err != nil {
		return ImageShape{}, err
	}
	return ConfigShape(m)
}
