// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/version"
)

// releaseHeading matches a released CHANGELOG section heading — "## [0.4.0] — …".
// The unreleased placeholder ("## [Unreleased]") does not match, so it may sit
// above the newest release without confusing this.
var releaseHeading = regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+(?:-rc\.\d+)?)\]`)

// TestVersionMatchesChangelog pins `wardyn --version` to the newest released
// CHANGELOG section. 0.3.1 shipped with version = "0.3.0" because nothing
// checked; this is that check.
func TestVersionMatchesChangelog(t *testing.T) {
	raw, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	m := releaseHeading.FindSubmatch(raw)
	if m == nil {
		t.Fatal("no `## [x.y.z]` release heading found in CHANGELOG.md")
	}
	if got, want := version.Version, string(m[1]); got != want {
		t.Fatalf("version = %q but the newest CHANGELOG section is [%s] — bump internal/version or add the section", got, want)
	}
}

// TestShippedVersionStringsAgree extends the same guarantee to the version
// strings no compiler and no other test touches. internal/version is now
// pinned above, but the Helm chart and the UI package manifest drift silently:
// values.yaml's comment claimed AppVersion was "0.0.1" while Chart.yaml said
// 0.3.1, and RELEASING.md's steps never mention bumping any of them.
//
// It covered MACHINE-READABLE files only, which is the mechanism behind every
// stale prose copy of the release literal: RELEASING.md step 1b names five
// places and the guard checked three, so the two INSTALLER URLs — the first
// command a new operator runs, in README.md and in install.sh's own header —
// were bumped by hand or not at all, and a values.yaml comment naming
// .Chart.AppVersion sat six patch releases behind. A version literal a human
// reads is exactly as wrong as one a machine reads.
//
// Deliberately NOT here: README.md's Status paragraph and the demo-asset links
// it pins. The Status line is prose about what a release ADDED, so bumping the
// number alone would make it wronger, not righter; each asset link pins the
// release that first shipped (or last re-recorded) its episode on purpose, not
// necessarily the current one. Neither is a mechanical restatement of
// internal/version, which is what this guard is for.
func TestShippedVersionStringsAgree(t *testing.T) {
	for _, tc := range []struct {
		file, pattern string
	}{
		{"../../deploy/helm/wardyn/Chart.yaml", `(?m)^version:\s*(\S+)`},
		{"../../deploy/helm/wardyn/Chart.yaml", `(?m)^appVersion:\s*"?([^"\s]+)"?`},
		// The runner chart is published beside it from 0.11.0-rc.8 and the release workflow refuses a tag it does not match.
		{"../../deploy/helm/wardyn-runnerd/Chart.yaml", `(?m)^version:\s*(\S+)`},
		{"../../deploy/helm/wardyn-runnerd/Chart.yaml", `(?m)^appVersion:\s*"?([^"\s]+)"?`},
		{"../../ui/package.json", `(?m)^\s*"version":\s*"([^"]+)"`},
		// The pinned one-line install URL, in both places RELEASING.md step 1b
		// names it. This is the command README's hero block and the installer's
		// own header tell an operator to paste, so a stale tag here installs the
		// PREVIOUS release while every machine-readable file says otherwise.
		{"../../README.md", `releases/download/v(\d+\.\d+\.\d+(?:-rc\.\d+)?)/install\.sh`},
		{"../../install.sh", `releases/download/v(\d+\.\d+\.\d+(?:-rc\.\d+)?)/install\.sh`},
		// values.yaml's readiness-probe note tells the operator which AppVersion
		// the empty image.tag resolves to — the number they compare their own pin
		// against before deciding to override the probe path.
		{"../../deploy/helm/wardyn/values.yaml", `(?m)^# image\.tag above resolves to \.Chart\.AppVersion, which is (\S+)`},
		// DESKTOP.md's real-hardware smoke recipe pins both image tags by hand
		// (the desktop tier's MDM config has no $WARDYN_VERSION to interpolate) —
		// X1a-F10: this went stale for a whole release cycle with nothing to
		// catch it.
		{"../../docs/DESKTOP.md", `WARDYN_WARDYND_IMAGE=ghcr\.io/cjohnstoniv/wardynd:(\S+)\|`},
		{"../../docs/DESKTOP.md", `WARDYN_PROXY_IMAGE=ghcr\.io/cjohnstoniv/wardyn-proxy:(\S+)\|`},
		// The image the desktop launcher and installer run when nothing names one.
		{"../../scripts/lib/common.sh", `WARDYN_RELEASE_WARDYND_IMAGE=ghcr\.io/cjohnstoniv/wardynd:(\S+)`},
	} {
		raw, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		m := regexp.MustCompile(tc.pattern).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("%s: no version matching %s", tc.file, tc.pattern)
		}
		if got := string(m[1]); got != version.Version {
			t.Errorf("%s has %q, want %q (keep every shipped version string in step with internal/version)", tc.file, got, version.Version)
		}
	}
}
