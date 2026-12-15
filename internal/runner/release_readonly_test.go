// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"maps"
	"strings"
	"testing"
)

// The test sets releaseReadOnlyRootImages, so it does not run in parallel.
func TestReleaseReadOnlyRootDigestsDropsMalformed(t *testing.T) {
	old := releaseReadOnlyRootImages
	t.Cleanup(func() { releaseReadOnlyRootImages = old })
	a, b, c := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, list string
		want       map[string]string
	}{
		{"unstamped", "", nil},
		{"two entries, spaces and a trailing comma", "agent-base=" + a + ", agent-codex-cli=" + b + ",", map[string]string{a: "agent-base", b: "agent-codex-cli"}},
		{"no name", "=" + a, nil},
		{"no digest", "agent-base", nil},
		{"short digest", "agent-base=sha256:abc", nil},
		{"upper-case digest", "agent-base=sha256:" + strings.Repeat("A", 64), nil},
		{"no algorithm", "agent-base=" + strings.Repeat("a", 64), nil},
		{"a malformed entry beside good ones", "bad," + "agent-base=" + a + ",x=sha256:zz,agent-aws-sso=" + c, map[string]string{a: "agent-base", c: "agent-aws-sso"}},
		{"the first entry of a digest wins", "agent-base=" + a + ",agent-full=" + a, map[string]string{a: "agent-base"}},
	} {
		releaseReadOnlyRootImages = tc.list
		if got := ReleaseReadOnlyRootDigests(); !maps.Equal(got, tc.want) {
			t.Errorf("%s: ReleaseReadOnlyRootDigests() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
