// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// proxyReadyRelease is the first release whose runner proxy listens only once it serves.
const proxyReadyRelease = "0.10.0-rc.2"

// warnOlderProxy says once, in runner mode, that the proxy image is a known release older than
// proxyReadyRelease: that proxy listens while it still refuses every request, so its pod reads Ready
// before it serves and a short run's recording upload can be refused. Its runs start as before. An
// image whose release cannot be read (a digest pin, a development build) is not judged.
func (d *Driver) warnOlderProxy() {
	if !d.runnerMode() {
		return
	}
	if tag := imageReleaseTag(d.cfg.ProxyImage); tag == "" || !releaseOlder(tag, proxyReadyRelease) {
		return
	}
	d.olderProxyWarned.Do(func() {
		slog.Warn("k8s: the proxy image is older than this runner; its pod reads ready before it serves, so a short run's recording can be lost",
			slog.String("image", d.cfg.ProxyImage), slog.String("needs", proxyReadyRelease),
			slog.String("fix", "have the organisation name this release's proxy image, or run setup with --proxy-image set to it"))
	})
}

// releaseTagRE is a release (X.Y.Z) or a release candidate (X.Y.Z-rc.N) image tag. It is the same
// pattern as releaseVersion in cmd/wardyn-runnerd (proxy_image.go), kept apart on purpose: change
// one and change the other. TestReleaseTagRETable and the same table in cmd/wardyn-runnerd pin the pair.
var releaseTagRE = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(?:-rc\.([0-9]+))?$`)

// imageReleaseTag is image's tag when it names a release, else "": a digest-only reference, an
// untagged one or a development tag has none.
func imageReleaseTag(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") || !releaseTagRE.MatchString(ref[i+1:]) {
		return ""
	}
	return ref[i+1:]
}

// releaseOlder reports whether release tag a is older than b: a release candidate is older than
// its release.
func releaseOlder(a, b string) bool {
	pa, pb := releaseParts(a), releaseParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func releaseParts(v string) [4]int {
	m := releaseTagRE.FindStringSubmatch(v)
	var p [4]int
	for i := range 3 {
		p[i], _ = strconv.Atoi(m[i+1])
	}
	p[3] = math.MaxInt // a release sorts after each of its candidates
	if m[4] != "" {
		p[3], _ = strconv.Atoi(m[4])
	}
	return p
}
