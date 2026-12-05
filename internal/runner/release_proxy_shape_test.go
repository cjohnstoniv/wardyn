// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
)

const (
	typeIndex    = "application/vnd.oci.image.index.v1+json"
	typeManifest = "application/vnd.oci.image.manifest.v1+json"
)

type (
	entryJSON = map[string]any
	plat      = map[string]string
)

func entry(digest, mt string, platform plat, annotations plat) entryJSON {
	e := entryJSON{"mediaType": mt, "digest": digest, "size": 5}
	if platform != nil {
		e["platform"] = platform
	}
	if annotations != nil {
		e["annotations"] = annotations
	}
	return e
}

func index(entries ...entryJSON) (string, map[string]any) {
	return typeIndex, map[string]any{"schemaVersion": 2, "mediaType": typeIndex, "manifests": entries}
}

func image(config string) (string, map[string]any) {
	return typeManifest, map[string]any{"schemaVersion": 2, "mediaType": typeManifest, "config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config, "size": 5}}
}

// shapeRegistry serves the bytes of each manifest as a registry would and reads them as the registry client does:
// imageadmit parses the answer (its media type, its fields), then the runner proves it. No network is involved.
type shapeRegistry map[string]struct {
	contentType string
	body        map[string]any
}

func (s shapeRegistry) put(digest string, ct string, body map[string]any) {
	s[digest] = struct {
		contentType string
		body        map[string]any
	}{ct, body}
}

func (s shapeRegistry) fetch(_ context.Context, _, digest string) (ProxyManifest, error) {
	m, ok := s[digest]
	if !ok {
		return ProxyManifest{}, errors.New("manifest unknown")
	}
	raw, _ := json.Marshal(m.body)
	parsed, err := imageadmit.ParseManifest(raw, m.contentType, "")
	if err != nil {
		return ProxyManifest{}, err
	}
	shape, err := imageadmit.ConfigShape(parsed)
	if err != nil {
		return ProxyManifest{}, err
	}
	// The registry here is keyed by the digest the image is asked for, not the hash of the canned bytes.
	out := ProxyManifestOf(shape)
	out.Digest = digest
	return out, nil
}

var (
	linuxAmd = plat{"os": "linux", "architecture": "amd64"}
	linuxArm = plat{"os": "linux", "architecture": "arm64"}
	attType  = plat{"vnd.docker.reference.type": "attestation-manifest"}
	unknown  = plat{"os": "unknown", "architecture": "unknown"}
)

// TestProveProxyImage_ThroughTheRegistryShape: ProveProxyImage reading what imageadmit parses. An index is not an image
// because it carries a config, no entry can be set aside by an annotation alone, a duplicate or platform-less entry is
// seen whatever the node is, and an attestation entry (reference type plus unknown/unknown) is the one thing ignored.
func TestProveProxyImage_ThroughTheRegistryShape(t *testing.T) {
	other := dg("7")
	cases := []struct {
		name, platform, cause string
		build                 func(s shapeRegistry)
	}{
		{"the release shape, an attestation beside it", "linux/arm64", "", func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(repushArm(), typeManifest, linuxArm, nil),
				entry(dg("9"), typeManifest, unknown, attType))))
		}},
		{"an index that carries a config is not an image", "linux/amd64", ProofCauseUnreadable, func(s shapeRegistry) {
			body := mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil)))
			body["config"] = map[string]any{"digest": cfgAmd}
			s.put(repushIdx, typeIndex, body)
		}},
		{"an image that lists entries is not an index", "linux/amd64", ProofCauseUnreadable, func(s shapeRegistry) {
			ct, body := image(cfgAmd)
			body["manifests"] = []entryJSON{entry(repushAmd, typeManifest, linuxAmd, nil)}
			s.put(repushIdx, ct, body)
		}},
		{"an entry that is another index", "linux/amd64", ProofCauseUnreadable, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(dg("4"), typeIndex, linuxArm, nil))))
		}},
		{"a runnable entry with an unrelated annotation still counts", "linux/arm64", ProofCauseNotRelease, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(other, typeManifest, linuxArm, plat{"org.example.note": "x"}))))
		}},
		{"the reference type on a real platform does not hide an entry", "linux/arm64", ProofCauseNotRelease, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(other, typeManifest, linuxArm, attType))))
		}},
		{"unknown/unknown without the reference type is checked", "", ProofCauseNotRelease, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(repushArm(), typeManifest, linuxArm, nil), entry(other, typeManifest, unknown, nil))))
		}},
		{"a duplicate of another platform is seen though the node is not that platform", "linux/arm64", ProofCauseAmbiguous, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(other, typeManifest, linuxAmd, nil), entry(repushArm(), typeManifest, linuxArm, nil))))
		}},
		{"a platform-less entry is seen though the node's platform has an entry", "linux/arm64", ProofCauseUnreadable, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushAmd, typeManifest, linuxAmd, nil), entry(repushArm(), typeManifest, linuxArm, nil), entry(other, typeManifest, nil, nil))))
		}},
		{"an arm64 variant entry that is not the release's is seen though the node pulls the other", "linux/arm64", ProofCauseNotRelease, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushArm(), typeManifest, plat{"os": "linux", "architecture": "arm64", "variant": "v8"}, nil),
				entry(other, typeManifest, plat{"os": "linux", "architecture": "arm64", "variant": "v9"}, nil))))
		}},
		{"two entries for one architecture and variant", "linux/arm64", ProofCauseAmbiguous, func(s shapeRegistry) {
			v8 := plat{"os": "linux", "architecture": "arm64", "variant": "v8"}
			s.put(repushIdx, typeIndex, mustBody(index(entry(repushArm(), typeManifest, v8, nil), entry(repushAmd, typeManifest, v8, nil))))
		}},
		{"an index of only attestations lists no image", "linux/arm64", ProofCauseUnreadable, func(s shapeRegistry) {
			s.put(repushIdx, typeIndex, mustBody(index(entry(dg("9"), typeManifest, unknown, attType))))
		}},
	}
	for _, c := range cases {
		stampedProof(t)
		s := shapeRegistry{}
		s.put(repushAmd, typeManifest, mustBody(image(cfgAmd)))
		s.put(repushArm(), typeManifest, mustBody(image(cfgArm)))
		s.put(other, typeManifest, mustBody(image(cfgOther)))
		c.build(s)
		_, err := ProveProxyImage(context.Background(), proofVersion, mirrorRepo+"@"+repushIdx, c.platform, s.fetch)
		if c.cause == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", c.name, err)
			}
			continue
		}
		if err == nil || proofCause(t, err) != c.cause {
			t.Errorf("%s: err = %v, want cause %s", c.name, err, c.cause)
		}
		if ProxyImageLoads(proofVersion, mirrorRepo+"@"+repushIdx, proofVersion) {
			t.Errorf("%s: refused, yet a gate passes it", c.name)
		}
	}
}

// mustBody drops the media type a fixture is served with and keeps its body.
func mustBody(_ string, body map[string]any) map[string]any { return body }
