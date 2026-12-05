// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "testing"

// Under egress.tls.post_quantum: require the server proves its proxy image with ProxyImageLoads at the floor
// 0.11.0-rc.13, through the stamped proxy digests (releaseProxyDigests): the documented pin form (the release
// repository by digest, as deploy/desktop/wardyn.env.example writes it), a tag pinned by digest and a mirror's copy
// by digest pass on a release build; a digest stamped for another component, a mirror by tag, an older release's
// tag and a development build do not.
func TestProxyImageLoads_PostQuantumFloor(t *testing.T) {
	old := releaseProxyDigests
	t.Cleanup(func() { releaseProxyDigests = old })
	releaseProxyDigests = testIdx + "," + testAmd + "," + testArm // the proxy image's own digests, and only those
	const floor = "0.11.0-rc.13"
	r := ReleaseProxyRepo
	for _, c := range []struct {
		v, image string
		want     bool
	}{
		{floor, r + "@" + testIdx, true},                               // the documented example's form
		{floor, r + ":" + floor + "@" + testAmd, true},                 // a tag pinned by digest
		{floor, "registry.corp.example/wardyn-proxy@" + testArm, true}, // a mirror's copy by digest
		{floor, r + ":" + floor, true},
		{"0.11.0", r + "@" + testIdx, true},
		{floor, r + "@" + testOther, false},                           // another component's digest (wardynd's, the config image's)
		{floor, "registry.corp.example/wardyn-proxy:" + floor, false}, // a mirror by tag
		{floor, r + ":0.11.0-rc.12", false},
		{"0.11.0-rc.12", r + "@" + testIdx, false}, // a stamped digest proves only the build's own release
		{"dev", r + "@" + testIdx, false},
		{floor, "", false},
	} {
		if got := ProxyImageLoads(c.v, c.image, floor); got != c.want {
			t.Errorf("ProxyImageLoads(%q, %q, %q) = %v, want %v", c.v, c.image, floor, got, c.want)
		}
	}
	releaseProxyDigests = "" // a build the release workflow did not stamp: only the release tag proves
	if ProxyImageLoads(floor, r+"@"+testIdx, floor) || !ProxyImageLoads(floor, r+":"+floor, floor) {
		t.Fatal("an unstamped build proved a digest, or refused the release tag")
	}
}
