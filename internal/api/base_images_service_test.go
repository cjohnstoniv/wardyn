// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"
)

const servicePrewrappedTestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestServicePrewrappedPrefix pins which values the security tier may write as a service identity's prewrapped_prefix:
// the image prefix grant form, naming a repository namespace and never a whole registry.
func TestServicePrewrappedPrefix(t *testing.T) {
	long := func(total int) string {
		const head, tail = "registry.example.com/", "/*"
		return head + strings.Repeat("a", total-len(head)-len(tail)) + tail
	}
	for _, tc := range []struct {
		grant string
		want  bool
	}{
		{"registry.example.com/team/*", true},
		{"registry.example.com:5000/team/*", true},
		{"docker.io/acme/*", true},
		{"localhost/x/*", true},
		{"registry.example.com/team/sub/*", true},
		{long(255), true},
		{"registry.example.com/*", false},
		{"REGISTRY.example.com/team/*", false},
		{"team/*", false},
		{"registry.example.com/team", false},
		{"registry.example.com/team:1/*", false},
		{"registry.example.com/team@sha256:../*", false},
		{"registry.example.com/../x/*", false},
		{"registry.example.com/./x/*", false},
		{"registry.example.com//x/*", false},
		{"*", false},
		{"", false},
		{" registry.example.com/team/*", false},
		{"registry.example.com/team/* ", false},
		{"registry.example.com/team/*\n", false},
		{long(256), false},
	} {
		if got := servicePrewrappedPrefixOK(tc.grant); got != tc.want {
			t.Errorf("servicePrewrappedPrefixOK(%q) = %v, want %v", tc.grant, got, tc.want)
		}
	}
	if prefix, ok := servicePrewrappedPrefix("registry.example.com/team/*"); !ok || prefix != "registry.example.com/team" {
		t.Errorf("servicePrewrappedPrefix = %q, %v, want the part before /*", prefix, ok)
	}
}

// TestServicePrewrappedCovers pins which references a prefix covers: canonical, under the prefix on a segment
// boundary, compared as typed. Spellings only the canonical round trip refuses (a percent-escape, an upper-case path,
// a second ":") must be false even where imagePrefixCovers alone answers true.
func TestServicePrewrappedCovers(t *testing.T) {
	d := "@" + servicePrewrappedTestDigest
	const team = "registry.example.com/team"
	for _, tc := range []struct {
		prefix, image string
		want          bool
	}{
		{team, "registry.example.com/team/x" + d, true},
		{team, "registry.example.com/team/x:1" + d, true},
		{team, "registry.example.com/team/a/b/c" + d, true},
		{team, "registry.example.com/team" + d, false},
		{team, "registry.example.com/team-evil/x" + d, false},
		{team, "registry.example.com/teamx/y" + d, false},
		{team, "REGISTRY.example.com/team/x" + d, false},
		{team, "registry.example.com:443/team/x" + d, false},
		{team, "registry.example.com/team/../other/x" + d, false},
		{team, "registry.example.com/team/./x" + d, false},
		{team, "registry.example.com/team//x" + d, false},
		{team, "registry.example.com/team/%2e%2e/x" + d, false},
		{team, "registry.example.com/team/X" + d, false},
		{team, "registry.example.com/team/x:a:b" + d, false},
		{team, "team/x" + d, false},
		{"docker.io/acme", "index.docker.io/acme/x" + d, false},
		{"docker.io/acme", "docker.io/acme/x" + d, true},
		{team, "registry.example.com/team/x*" + d, false},
		{team, `registry.example.com/team/x\y` + d, false},
		{team, "registry.example.com/team/x:" + strings.Repeat("a", 129) + d, false},
		{team, "registry.example.com/team/x@sha256:" + strings.ToUpper(strings.TrimPrefix(servicePrewrappedTestDigest, "sha256:")), false},
		// Under the prefix and canonical: the digest requirement is the door's own 400 (prewrappedPinned), not a prefix rule.
		{team, "registry.example.com/team/x:1", true},
		{"registry.example.com:5000/team", "registry.example.com:50000/team/x" + d, false},
		{"registry.example.com:5000/team", "registry.example.com/team/x" + d, false},
		{"registry.example.com:5000/team", "registry.example.com:5000/team/x" + d, true},
	} {
		if got := servicePrewrappedCovers(tc.prefix, tc.image); got != tc.want {
			t.Errorf("servicePrewrappedCovers(%q, %q) = %v, want %v", tc.prefix, tc.image, got, tc.want)
		}
	}
}
