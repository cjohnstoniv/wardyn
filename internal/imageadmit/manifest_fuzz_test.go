// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import "testing"

// FuzzParseManifest: a registry's manifest is read as hostile input, so no body or content type may panic the
// parser. Run as a test it runs the seeds only.
func FuzzParseManifest(f *testing.F) {
	f.Add(imageBody, ociManifestType)
	f.Add([]byte(`{"schemaVersion":2,"mediaType":"`+ociIndexType+`","manifests":[{"mediaType":"`+ociManifestType+`","digest":"sha256:x","size":1,"platform":{"os":"linux","architecture":"amd64"}}]}`), ociIndexType)
	f.Add([]byte(`{}`), "")
	f.Add([]byte(`[`), ociManifestType)
	f.Add([]byte(`{"schemaVersion":2,"layers":null,"config":null}`), "application/vnd.docker.distribution.manifest.v2+json")
	f.Add([]byte{}, ociIndexType)
	f.Fuzz(func(t *testing.T, body []byte, contentType string) {
		_, _ = ParseManifest(body, contentType, "")
	})
}
