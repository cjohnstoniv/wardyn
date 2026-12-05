// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"slices"
	"strings"
	"testing"
)

// The tests here do not run in parallel: TestProxyImageLoadsAndRunInputs_Stamped sets releaseProxyDigests.

var (
	testIdx   = "sha256:" + strings.Repeat("1", 64)
	testAmd   = "sha256:" + strings.Repeat("2", 64)
	testArm   = "sha256:" + strings.Repeat("3", 64)
	testOther = "sha256:" + strings.Repeat("4", 64)
)

// TestProxyImageRelease pins what proves a release proxy image: the release repository by release tag, or any
// repository pinned to one of the judging binary's digests. A tag elsewhere, another digest and a development build
// prove nothing.
func TestProxyImageRelease(t *testing.T) {
	const v = "0.11.0-rc.12"
	r := ReleaseProxyRepo
	d := []string{testIdx, testAmd, testArm}
	cases := []struct{ image, want string }{
		{r + ":0.11.0-rc.12", v},
		{r + ":0.12.0", "0.12.0"},
		{"registry.example/wardyn-proxy:0.11.0-rc.12@" + testIdx, v},
		{"registry.example/wardyn-proxy@" + testAmd, v},
		{"registry.example:5000/a/wardyn-proxy:0.10.0@" + testArm, v}, // the tag is ignored
		{r + ":0.11.0-rc.12@" + testIdx, v},
		{r + ":0.11.0-rc.12@" + testOther, ""},
		{"registry.example/wardyn-proxy:0.11.0-rc.12", ""},
		{"registry.example/wardyn-proxy@" + testOther, ""},
		{"registry.example/wardyn-proxy@sha256:abc", ""},
		{"registry.example/wardyn-proxy@" + testIdx + "@" + testIdx, ""},
		{r + ":latest", ""},
		{r, ""},
		{r + "-other:0.11.0-rc.12", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := ProxyImageRelease(v, d, c.image); got != c.want {
			t.Errorf("ProxyImageRelease(%q, %q) = %q, want %q", v, c.image, got, c.want)
		}
		if !strings.Contains(c.image, "@") {
			continue
		}
		if got := ProxyImageRelease("0.11.0-rc.12+abc123", d, c.image); got != "" {
			t.Errorf("development build: ProxyImageRelease(%q) = %q, want \"\"", c.image, got)
		}
		if got := ProxyImageRelease(v, nil, c.image); got != "" {
			t.Errorf("no digests: ProxyImageRelease(%q) = %q, want \"\"", c.image, got)
		}
	}
}

// TestReleaseProxyDigests pins the stamp's parse: sha256 digests in order, anything else dropped, none unstamped.
func TestReleaseProxyDigests(t *testing.T) {
	old := releaseProxyDigests
	t.Cleanup(func() { releaseProxyDigests = old })
	releaseProxyDigests = testIdx + "," + testAmd + ",bad, " + testArm + ","
	if got, want := ReleaseProxyDigests(), []string{testIdx, testAmd}; !slices.Equal(got, want) {
		t.Errorf("ReleaseProxyDigests() = %q, want %q", got, want)
	}
	releaseProxyDigests = ""
	if got := ReleaseProxyDigests(); got != nil {
		t.Errorf("unstamped ReleaseProxyDigests() = %q, want nil", got)
	}
}

// TestReleaseAtLeast pins release ordering across candidates and finals, and refuses anything not a release.
func TestReleaseAtLeast(t *testing.T) {
	cases := []struct {
		v, floor string
		want     bool
	}{
		{"0.11.0-rc.12", "0.11.0-rc.2", true},
		{"0.11.0-rc.2", "0.11.0-rc.12", false},
		{"0.11.0", "0.11.0-rc.12", true},
		{"0.11.0-rc.12", "0.11.0", false},
		{"0.11.0-rc.12+abc123", "0.11.0-rc.2", false},
		{"0.11.0-rc.12", "test", false},
	}
	for _, c := range cases {
		if got := ReleaseAtLeast(c.v, c.floor); got != c.want {
			t.Errorf("ReleaseAtLeast(%q, %q) = %v, want %v", c.v, c.floor, got, c.want)
		}
	}
}

// TestProxyImageLoadsAndRunInputs_Stamped runs both build-facing rules on a build stamped with release digests.
func TestProxyImageLoadsAndRunInputs_Stamped(t *testing.T) {
	old := releaseProxyDigests
	t.Cleanup(func() { releaseProxyDigests = old })
	releaseProxyDigests = testIdx + "," + testAmd + "," + testArm
	const v = "0.11.0-rc.12"
	r := ReleaseProxyRepo
	loads := []struct {
		image, floor string
		want         bool
	}{
		{"m/p@" + testArm, v, true},
		{"m/p@" + testArm, "0.11.0", false},
		{"m/p@" + testArm, "0.11.0-rc.11", true},
	}
	for _, c := range loads {
		if got := ProxyImageLoads(v, c.image, c.floor); got != c.want {
			t.Errorf("ProxyImageLoads(%q, %q, %q) = %v, want %v", v, c.image, c.floor, got, c.want)
		}
	}
	inputs := []struct {
		v, image string
		want     bool
	}{
		{v, "m/p@" + testIdx, true},
		{v, r + ":0.11.1", false},
		{v, r + ":" + v, true},
		{"0.11.0-rc.12+abc", "m/p@" + testIdx, false},
	}
	for _, c := range inputs {
		if got := RunInputsProxyImage(c.v, c.image); got != c.want {
			t.Errorf("RunInputsProxyImage(%q, %q) = %v, want %v", c.v, c.image, got, c.want)
		}
	}
}
