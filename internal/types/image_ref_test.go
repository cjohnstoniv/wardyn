// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSafeImageRef(t *testing.T) {
	for ref, want := range map[string]bool{
		"mirror.corp/wardyn-proxy:0.9.1-arm64":        true,
		"ghcr.io/cjohnstoniv/wardyn-proxy@sha256:abc": true,
		"":                       false,
		"img:1\nWARDYN_X=1":      false,
		"img:1 --privileged":     false,
		strings.Repeat("a", 513): false,
	} {
		if got := SafeImageRef(ref); got != want {
			t.Errorf("SafeImageRef(%q) = %v, want %v", ref, got, want)
		}
	}
}

// Every reference form against every row form: a match needs the same repository and the same digest, and
// ignores the tag; a reference or row named by tag alone, another repository and another digest never match.
func TestSameDigestImage(t *testing.T) {
	d, other := "sha256:"+strings.Repeat("ab", 32), "sha256:"+strings.Repeat("cd", 32)
	for _, tc := range []struct {
		ref, row string
		want     bool
	}{
		{"ghcr.io/acme/agent@" + d, "ghcr.io/acme/agent@" + d, true},
		{"ghcr.io/acme/agent:1@" + d, "ghcr.io/acme/agent@" + d, true},
		{"ghcr.io/acme/agent@" + d, "ghcr.io/acme/agent:1@" + d, true},
		{"ghcr.io/acme/agent:1@" + d, "ghcr.io/acme/agent:2@" + d, true},
		{"mirror:5000/acme/agent:1@" + d, "mirror:5000/acme/agent@" + d, true},
		{"mirror:5000/acme/agent@" + d, "mirror:5001/acme/agent@" + d, false},
		{"ghcr.io/acme/agent:1@" + d, "ghcr.io/acme/other@" + d, false},
		{"ghcr.io/acme/agent@" + d, "ghcr.io/acme/agent@" + other, false},
		{"ghcr.io/acme/agent:1@" + d, "ghcr.io/acme/agent:1@" + other, false},
		{"ghcr.io/acme/agent:1", "ghcr.io/acme/agent@" + d, false},
		{"ghcr.io/acme/agent:1", "ghcr.io/acme/agent:1", false},
		{"ghcr.io/acme/agent@" + d, "ghcr.io/acme/agent:1", false},
		{"ubuntu@" + d, "docker.io/library/ubuntu@" + d, false},
		{"ghcr.io/acme/agent@sha256:AB" + strings.Repeat("ab", 31), "ghcr.io/acme/agent@sha256:AB" + strings.Repeat("ab", 31), false},
		{"ghcr.io/acme/agent@" + d[:20], "ghcr.io/acme/agent@" + d[:20], false},
		{"ghcr.io/acme/agent@x@" + d, "ghcr.io/acme/agent@" + d, false},
		{"ghcr.io/acme/my agent@" + d, "ghcr.io/acme/my agent@" + d, false},
		{":1@" + d, ":2@" + d, false},
	} {
		if got := SameDigestImage(tc.ref, tc.row); got != tc.want {
			t.Errorf("SameDigestImage(%q, %q) = %v, want %v", tc.ref, tc.row, got, tc.want)
		}
	}
}

// The row spelled as the reference wins whatever its check; else a ready row of the same repository and digest,
// then the oldest, then the lower id.
func TestPrewrappedRowFor(t *testing.T) {
	d := "sha256:" + strings.Repeat("ab", 32)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	row := func(image, status string, age int, id string) BaseImageEntry {
		return BaseImageEntry{ID: uuid.MustParse(id), Image: image, CreatedAt: at.Add(-time.Duration(age) * time.Hour),
			Check: &BaseImageCheck{Status: status}}
	}
	exact := row("r/a:1@"+d, BaseImageCheckRefused, 0, "00000000-0000-0000-0000-000000000003")
	bare := row("r/a@"+d, BaseImageCheckReady, 1, "00000000-0000-0000-0000-000000000002")
	oldRefused := row("r/a:0@"+d, BaseImageCheckRefused, 9, "00000000-0000-0000-0000-000000000001")
	twinA := row("r/a:2@"+d, BaseImageCheckChecking, 5, "00000000-0000-0000-0000-00000000000a")
	twinB := row("r/a:3@"+d, BaseImageCheckChecking, 5, "00000000-0000-0000-0000-00000000000b")
	foreign := row("r/b@"+d, BaseImageCheckReady, 20, "00000000-0000-0000-0000-000000000004")
	for _, tc := range []struct {
		name string
		ref  string
		rows []BaseImageEntry
		want *BaseImageEntry
	}{
		{"the exact spelling, though not ready", exact.Image, []BaseImageEntry{bare, exact, oldRefused}, &exact},
		{"a ready row before an older one that is not", "r/a:9@" + d, []BaseImageEntry{oldRefused, bare}, &bare},
		{"the oldest when none is ready", "r/a@" + d, []BaseImageEntry{exact, oldRefused}, &oldRefused},
		{"the lower id at the same age", "r/a@" + d, []BaseImageEntry{twinB, twinA}, &twinA},
		{"another repository is no match", "r/c@" + d, []BaseImageEntry{foreign, bare}, nil},
		{"a tag alone matches no digest row", "r/a:1", []BaseImageEntry{exact, bare}, nil},
		{"no rows", "r/a@" + d, nil, nil},
	} {
		got, ok := PrewrappedRowFor(tc.ref, tc.rows)
		switch {
		case tc.want == nil && ok:
			t.Errorf("%s: got %s, want no row", tc.name, got.Image)
		case tc.want != nil && (!ok || got.ID != tc.want.ID):
			t.Errorf("%s: got %s (ok %v), want %s", tc.name, got.Image, ok, tc.want.Image)
		}
	}
}
