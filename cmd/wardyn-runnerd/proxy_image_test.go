// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/runneridentity"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

func TestReleaseProxyImageIsTheVersionsOwn(t *testing.T) {
	for version, want := range map[string]string{
		"0.9.1":             "ghcr.io/cjohnstoniv/wardyn-proxy:0.9.1",
		"0.9.1-rc.3":        "ghcr.io/cjohnstoniv/wardyn-proxy:0.9.1-rc.3",
		"0.9.1+abc123def":   "",
		"0.9.1+abc-dirty":   "",
		"0.9.1-rc.3+abc123": "",
	} {
		old := buildVersion
		buildVersion = func() string { return version }
		got := releaseProxyImage()
		buildVersion = old
		if got != want {
			t.Errorf("%s: %q, want %q", version, got, want)
		}
	}
}

// serve's proxy image is, in order, --proxy-image, WARDYN_PROXY_IMAGE, the image the organisation named
// at registration (runner.json), and this binary's release image.
func TestServeProxyImagePrecedence(t *testing.T) {
	old := buildVersion
	buildVersion = func() string { return "0.9.1" }
	t.Cleanup(func() { buildVersion = old })
	const release, fromFlag, fromEnv, fromIdentity = "ghcr.io/cjohnstoniv/wardyn-proxy:0.9.1", "flag/proxy:1", "env/proxy:1", "mirror/proxy:1"
	for _, tc := range []struct {
		name, flag, env, identity, want string
	}{
		{"flag", fromFlag, fromEnv, fromIdentity, fromFlag},
		{"environment", "", fromEnv, fromIdentity, fromEnv},
		{"identity", "", "", fromIdentity, fromIdentity},
		{"release", "", "", "", release},
		// An unmarked release image in the environment is what a setup before 0.9.3 derived, not a pin.
		{"stale derived environment", "", "ghcr.io/cjohnstoniv/wardyn-proxy:0.9.0", fromIdentity, fromIdentity},
		// A setup writes the image the organisation named unmarked; it is that answer, not a pin.
		{"environment equal to the identity's", "", fromIdentity, fromIdentity, fromIdentity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			defer org.Close()
			stateDir := filepath.Join(t.TempDir(), "runner")
			key, err := runneridentity.Generate(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			id := runneridentity.Identity{RunnerID: uuid.New(), PrivateKey: key, Fingerprint: runnerwire.Fingerprint(key.Public().(ed25519.PublicKey)),
				OrgURLSHA256: federation.OrgURLSHA256(org.URL), ProxyImage: tc.identity}
			if err := runneridentity.Save(stateDir, id); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WARDYN_PROXY_IMAGE", tc.env)
			var got string
			cmd := newServeCommand(func(_ context.Context, _ runneridentity.Identity, _ string, opts serveOptions) (runnerRuntime, error) {
				got = opts.proxyImage
				return runnerRuntime{}, errors.New("stop")
			})
			args := []string{"--org", org.URL, "--state-dir", stateDir}
			if tc.flag != "" {
				args = append(args, "--proxy-image", tc.flag)
			}
			cmd.SetArgs(args)
			cmd.SetOut(&strings.Builder{})
			cmd.SetErr(&strings.Builder{})
			_ = cmd.Execute()
			if got != tc.want {
				t.Errorf("serve ran with proxy image %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProxyImagePinned(t *testing.T) {
	none := func(string) string { return "" }
	marked := func(k string) string {
		if k == "WARDYN_PROXY_IMAGE_PINNED" {
			return "1"
		}
		return ""
	}
	const release, mirror = "ghcr.io/cjohnstoniv/wardyn-proxy:0.9.0", "mirror.corp/wardyn-proxy:0.9.0"
	for _, tc := range []struct {
		name, image, identity string
		flag                  bool
		getenv                func(string) string
		want                  bool
	}{
		{"nothing named", "", "", true, marked, false},
		{"flag", release, "", true, none, true},
		{"marked by setup", release, "", false, marked, true},
		{"unmarked release image", release, "", false, none, false},
		{"unmarked mirror", mirror, "", false, none, true},
		{"the image the organisation named at registration", mirror, mirror, false, none, false},
		{"marked, though it is the organisation's", mirror, mirror, false, marked, true},
	} {
		if got := proxyImagePinned(tc.image, tc.identity, tc.flag, tc.getenv); got != tc.want {
			t.Errorf("%s: pinned = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The organisation's answer at connect moves an unpinned runner to its image, once per change, ignores
// an unusable answer, and never touches a pinned runner.
func TestFollowOrgProxyImage(t *testing.T) {
	var set []string
	follow := followOrgProxyImage("org/proxy:1", false, func(s string) { set = append(set, s) })
	for _, answer := range []string{"org/proxy:1", "org/proxy:2", "org/proxy:2", "bad image;rm", "org/proxy:3"} {
		follow(answer)
	}
	if want := []string{"org/proxy:2", "org/proxy:3"}; strings.Join(set, ",") != strings.Join(want, ",") {
		t.Errorf("applied %v, want %v", set, want)
	}
	// A pinned runner's hook only warns: it never applies an answer.
	followOrgProxyImage("pinned/proxy:1", true, func(string) { t.Error("a pinned image was replaced") })("org/proxy:2")
}

// A pinned runner never takes the organisation's image, but it warns once for each distinct answer that
// names a different release; equal releases, development tags and an unpinned runner stay quiet.
func TestPinnedProxyImageWarnsOnSkew(t *testing.T) {
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	warnings := func() int { return strings.Count(buf.String(), "level=WARN") }
	const old, current = "mirror.example/wardyn-proxy:0.9.3", "mirror.example/wardyn-proxy:0.9.5"
	set := func(string) { t.Error("a pinned runner took the organisation's image") }
	hook := followOrgProxyImage(old, true, set)
	if hook == nil {
		t.Fatal("a pinned runner has no hook to warn from")
	}
	hook(current)
	hook(current)
	if warnings() != 1 || !strings.Contains(buf.String(), old) || !strings.Contains(buf.String(), current) {
		t.Fatalf("0.9.3 against 0.9.5 warned %d times, want once naming both images:\n%s", warnings(), buf.String())
	}
	hook("mirror.example/wardyn-proxy:0.9.6")
	if warnings() != 2 {
		t.Fatalf("a second distinct answer warned %d times in all, want 2", warnings())
	}
	before := warnings()
	hook(old)
	followOrgProxyImage(old, true, set)("mirror.example/wardyn-proxy:dev")
	followOrgProxyImage("mirror.example/wardyn-proxy:latest", true, set)(current)
	followOrgProxyImage(old, true, set)("mirror.example/wardyn-proxy@sha256:" + strings.Repeat("a", 64))
	if warnings() != before {
		t.Fatalf("equal releases and non-release tags warned:\n%s", buf.String())
	}
	var took []string
	followOrgProxyImage(old, false, func(s string) { took = append(took, s) })(current)
	if len(took) != 1 || warnings() != before {
		t.Fatalf("an unpinned runner took %v and warned %d times", took, warnings()-before)
	}
}

func TestWarnPinnedProxyImageSkewAtStartup(t *testing.T) {
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for pinned, runner := range map[string]string{
		"m/p:0.9.5": "0.9.5", "m/p:dev": "0.9.5", "m/p:0.9.3": "0.9.5+abc123", "m/p": "0.9.5",
	} {
		warnPinnedProxyImageSkew(pinned, runner)
	}
	if buf.Len() != 0 {
		t.Fatalf("a matching, development or unversioned pin warned:\n%s", buf.String())
	}
	warnPinnedProxyImageSkew("m/p:0.9.3", "0.9.5")
	if !strings.Contains(buf.String(), "m/p:0.9.3") || !strings.Contains(buf.String(), "0.9.5") {
		t.Fatalf("no skew warning naming both:\n%s", buf.String())
	}
}

// A stamped runner whose proxy image proves no release warns once at startup, naming the digest pin; an unstamped one,
// no image and a provable image stay silent.
func TestWarnUnprovenProxyImage(t *testing.T) {
	var buf strings.Builder
	prev, oldVersion, oldDigests := slog.Default(), buildVersion, releaseDigests
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev); buildVersion, releaseDigests = oldVersion, oldDigests })
	buildVersion = func() string { return "0.11.0-rc.12" }
	idx := "sha256:" + strings.Repeat("1", 64)
	releaseDigests = func() []string { return nil }
	warnUnprovenProxyImage("registry.example/wardyn-proxy:0.11.0-rc.12")
	releaseDigests = func() []string { return []string{idx} }
	for _, image := range []string{"", releaseProxyRepo + ":0.11.0-rc.12", "registry.example/wardyn-proxy@" + idx} {
		warnUnprovenProxyImage(image)
	}
	if buf.Len() != 0 {
		t.Fatalf("an unstamped runner, no image or a provable image warned:\n%s", buf.String())
	}
	warnUnprovenProxyImage("registry.example:5000/wardyn-proxy:0.11.0-rc.12")
	if want := "--proxy-image registry.example:5000/wardyn-proxy@" + idx; !strings.Contains(buf.String(), want) {
		t.Fatalf("no warning naming %q:\n%s", want, buf.String())
	}
}

// releaseTagCases is the same table of tags as in internal/runner/k8s/release_tag_test.go, which
// checks that package's releaseTagRE on it: the two release patterns must agree on every row.
var releaseTagCases = map[string]bool{
	"1.2.3":          true,
	"0.10.0":         true,
	"0.10.0-rc.2":    true,
	"10.20.30-rc.0":  true,
	"":               false,
	"1.2":            false,
	"1.2.3.4":        false,
	"v1.2.3":         false,
	"1.2.3-rc":       false,
	"1.2.3-rc.":      false,
	"1.2.3-rc.x":     false,
	"1.2.3-beta.1":   false,
	"1.2.3+abc123":   false,
	"1.2.3-rc.1+abc": false,
	" 1.2.3":         false,
	"1.2.3\n":        false,
	"latest":         false,
	"main":           false,
}

func TestReleaseVersionTable(t *testing.T) {
	for tag, want := range releaseTagCases {
		if got := releaseVersion.MatchString(tag); got != want {
			t.Errorf("releaseVersion.MatchString(%q) = %v, want %v", tag, got, want)
		}
	}
}

// run_inputs is offered on exactly this build's published proxy image: no mirror, no digest pin, no other tag, and
// nothing on a build that has no published image. This test binary carries no release digests; internal/runner's TestProxyImageRelease covers a stamped build.
func TestRunInputsProxyImage_ExactCanonicalOnly(t *testing.T) {
	old := buildVersion
	t.Cleanup(func() { buildVersion = old })
	buildVersion = func() string { return "0.11.0" }
	canonical := "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0"
	for image, want := range map[string]bool{
		canonical: true,
		canonical + "@sha256:" + strings.Repeat("a", 64): false,
		"ghcr.io/cjohnstoniv/wardyn-proxy:0.11.1":        false,
		"registry.example/wardyn-proxy:0.11.0":           false,
		"ghcr.io/cjohnstoniv/wardyn-proxy":               false,
		"":                                               false,
	} {
		if got := runInputsProxyImage(image); got != want {
			t.Errorf("runInputsProxyImage(%q) = %v, want %v", image, got, want)
		}
	}
	buildVersion = func() string { return "0.11.0+abc123" }
	if runInputsProxyImage(canonical) || runInputsProxyImage("") {
		t.Error("a dev build offered run inputs")
	}
}

// trace is offered on a published release proxy image of this runner's own release or a later one: no mirror, no
// digest pin, no custom repository, no older release, and nothing on a build that has no published image. This test binary carries no release digests; internal/runner's TestProxyImageRelease covers a stamped build.
func TestTraceProxyImage(t *testing.T) {
	old := buildVersion
	t.Cleanup(func() { buildVersion = old })
	buildVersion = func() string { return "0.11.0-rc.11" }
	r := releaseProxyRepo
	digest := "@sha256:" + strings.Repeat("a", 64)
	rows := map[string]bool{
		r + ":0.11.0-rc.11": true,
		r + ":0.11.0-rc.12": true,
		r + ":0.11.0":       true,
		r + ":0.12.1":       true,

		r + ":0.11.0-rc.10": false,
		r + ":0.10.6":       false,
		"example.com/other/wardyn-proxy:0.11.0-rc.11":          false,
		"mirror.example/cjohnstoniv/wardyn-proxy:0.11.0-rc.11": false,
		r + ":0.11.0-rc.11" + digest:                           false,
		r + digest:                                             false,
		r + ":latest":                                          false,
		r + "-other:0.11.0-rc.11":                              false,
		"":                                                     false,
	}
	for image, want := range rows {
		if got := traceProxyImage(image); got != want {
			t.Errorf("traceProxyImage(%q) = %v, want %v", image, got, want)
		}
	}
	buildVersion = func() string { return "dev" }
	for image := range rows {
		if traceProxyImage(image) {
			t.Errorf("a development build offered trace on %q", image)
		}
	}
}
