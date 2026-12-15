// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "strings"

// releaseReadOnlyRootImages is the agent images this release ran with a read-only root filesystem, comma separated,
// each "<name>=sha256:<hex>": the image's name in the driver's recipe table and the digest of the image the release
// built and verified. The release workflow stamps it (-ldflags -X) into the wardynd and wardyn-runnerd binaries it
// builds once those images exist, in the same way as releaseProxyDigests; every other build has none, so no image
// matches in one. Only digests are stamped: the writable paths of an image are code, reviewed with the code.
var releaseReadOnlyRootImages string

// ReleaseReadOnlyRootDigests maps each digest stamped into this build (releaseReadOnlyRootImages) to its image name,
// and is nil for a build the release workflow did not stamp. An entry that is not "<name>=sha256:<64 hex>" is
// dropped, and the first entry of a digest wins.
func ReleaseReadOnlyRootDigests() map[string]string {
	var out map[string]string
	for _, e := range strings.Split(releaseReadOnlyRootImages, ",") {
		name, digest, ok := strings.Cut(strings.TrimSpace(e), "=")
		if !ok || name == "" || !proxyDigestRE.MatchString(digest) {
			continue
		}
		if _, dup := out[digest]; dup {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[digest] = name
	}
	return out
}
