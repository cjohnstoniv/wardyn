// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

// releaseProxyDigests is this release's proxy image digests, comma separated, each "sha256:<hex>": the multi-platform
// index first, then each linux platform's manifest. The release workflow stamps it (-ldflags -X) into the
// wardyn-runnerd binaries it builds once that image exists; every other build has none.
var releaseProxyDigests string

// proxyDigestRE is one image digest in the form an engine checks a pull against.
var proxyDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ReleaseProxyDigests is the release proxy image digests stamped into this build, nil for a build the release
// workflow did not stamp. An entry that is not a sha256 digest is dropped.
func ReleaseProxyDigests() []string {
	var out []string
	for _, d := range strings.Split(releaseProxyDigests, ",") {
		if proxyDigestRE.MatchString(d) {
			out = append(out, d)
		}
	}
	return out
}

// ProxyImageRelease is the release whose published proxy image image provably is, or "" when nothing proves one. v is
// the judging binary's own version and digests its ReleaseProxyDigests. Two things prove it:
//   - ReleaseProxyRepo:<release> exactly, a repository only the release workflow publishes to;
//   - any repository, tagged or not, pinned to one of digests: release v's image whatever the tag says, because the
//     engine that pulls it checks the content against the digest, so a mirror cannot serve other bytes under it.
//
// A tag in any other repository, a digest this binary was not stamped with and a development build prove nothing.
func ProxyImageRelease(v string, digests []string, image string) string {
	if tag, ok := strings.CutPrefix(image, ReleaseProxyRepo+":"); ok && ReleaseVersion.MatchString(tag) {
		return tag
	}
	if _, digest, pinned := strings.Cut(image, "@"); pinned && ReleaseVersion.MatchString(v) &&
		proxyDigestRE.MatchString(digest) && slices.Contains(digests, digest) {
		return v
	}
	return ""
}

// ReleaseAtLeast reports whether v and floor are releases (ReleaseVersion) and v is floor or a later one.
func ReleaseAtLeast(v, floor string) bool {
	return ReleaseVersion.MatchString(v) && ReleaseVersion.MatchString(floor) && semver.Compare("v"+v, "v"+floor) >= 0
}

// ProxyImageLoads reports whether image is provably a release proxy image no older than floor (ProxyImageRelease with
// this build's digests), so it loads every proxy key floor's proxy does: a later release's proxy loads every key an
// earlier one did (removing one changes the config-keys golden, a reviewed change). It is the one rule for every
// image-gated proxy key, on a runner and on this server.
func ProxyImageLoads(v, image, floor string) bool {
	return ReleaseAtLeast(ProxyImageRelease(v, ReleaseProxyDigests(), image), floor)
}
