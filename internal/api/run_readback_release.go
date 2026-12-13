// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// The release comparisons policy readback judges a runner's or a proxy image's version by
// (run_proxy_readback.go): the pattern, then the comparison and the tag read.

// readbackReleaseRE is a release (X.Y.Z) or release candidate (X.Y.Z-rc.N). It is the pattern
// internal/runner/k8s's releaseTagRE and cmd/wardyn-runnerd's releaseVersion hold: change one, change all.
var readbackReleaseRE = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(?:-rc\.([0-9]+))?$`)

// releaseBefore reports whether v parses as a release older than floor. Anything that does
// not parse (empty, a development tag, a digest) is not evidence, and reads as not older. A build from
// a checkout reports its release with a "+<commit>[-dirty]" suffix (internal/version), which is dropped
// first: such a build at an older release has no hash to report, so it reads as that release.
func releaseBefore(v, floor string) bool {
	v, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "+")
	a, ok := releaseRank(v)
	if !ok {
		return false
	}
	b, _ := releaseRank(floor)
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func releaseRank(v string) ([4]int, bool) {
	var p [4]int
	m := readbackReleaseRE.FindStringSubmatch(v)
	if m == nil {
		return p, false
	}
	for i := range 3 {
		p[i], _ = strconv.Atoi(m[i+1])
	}
	p[3] = math.MaxInt // a release sorts after each of its candidates
	if m[4] != "" {
		p[3], _ = strconv.Atoi(m[4])
	}
	return p, true
}

// proxyImageRelease is image's tag when it names a release, else "" (an untagged or digest-only
// reference, or a development tag), as internal/runner/k8s's imageReleaseTag reads it.
func proxyImageRelease(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") || !readbackReleaseRE.MatchString(ref[i+1:]) {
		return ""
	}
	return ref[i+1:]
}
