// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// releaseVersion is a release (X.Y.Z) or a release candidate (X.Y.Z-rc.N); see runner.ReleaseVersion.
var releaseVersion = runner.ReleaseVersion

// buildVersion is this binary's version, swapped in tests.
var buildVersion = version.String

// releaseProxyRepo is where release proxy images are published.
const releaseProxyRepo = runner.ReleaseProxyRepo

// releaseProxyImage is the published proxy image built from this binary's version, or "" on a
// development build, which has no matching image.
func releaseProxyImage() string { return runner.ReleaseProxyImage(buildVersion()) }

// runInputsProxyImage reports whether image is provably this build's own release proxy image (runner.RunInputsProxyImage).
func runInputsProxyImage(image string) bool { return runner.RunInputsProxyImage(buildVersion(), image) }

// traceProxyImage reports whether image is provably a release proxy image that loads the trace key and every other key
// of this runner's release (ado_grant.cli_tenant_id; the driver predicate ADOCLIProxyOK): a release no older than this
// runner's own (runner.ProxyImageLoads), shown by the release repository's tag, by a digest the release workflow
// stamped into this binary, or by an image config it stamped (proveProxyImage). A mirror or custom repository by tag
// alone, another digest, an older release and a development build of this runner never qualify, whatever the image holds.
func traceProxyImage(image string) bool {
	return runner.ProxyImageLoads(buildVersion(), image, buildVersion())
}

// releaseDigests is this binary's release proxy image digests (runner.ReleaseProxyDigests), swapped in tests.
var releaseDigests = runner.ReleaseProxyDigests

// warnUnprovenProxyImage says, at startup, when this runner cannot prove image is a release proxy image
// (runner.ProxyImageRelease), so it offers no traced runs and no run inputs, and names the pin that would prove it:
// the image's repository at this release's index digest. A binary the release workflow did not stamp says nothing, and
// neither does an image pinned by digest that a registry read can still prove (proveProxyImage says how that ended).
func warnUnprovenProxyImage(image string) {
	digests, own := releaseDigests(), buildVersion()
	if image == "" || len(digests) == 0 || runner.ProxyImageRelease(own, digests, image) != "" || runner.ProxyImageNeedsContentProof(own, image) {
		return
	}
	repo, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(repo, ":"); i >= 0 && !strings.Contains(repo[i:], "/") {
		repo = repo[:i]
	}
	slog.WarnContext(context.Background(), "this runner offers no traced runs and no run inputs: its proxy image is not provably this release's",
		"image", image, "fix", "pin the mirror's copy of release "+own+" by digest: --proxy-image "+repo+"@"+digests[0]+
			" (a copy pushed again under another digest is accepted when pinned by that digest and its image config is this release's)")
}

// proxyImageGiven is whether the proxy image was named for serve outside the environment: on the command
// line, in a managed profile (which an administrator pushed on purpose) or in runnerd.json.
func proxyImageGiven(cfg runnerConfig) bool {
	src := cfg.field("proxy_image").Source
	return strings.HasPrefix(src, sourceFlag) || strings.HasPrefix(src, sourceManaged) || strings.HasPrefix(src, sourceFile)
}

// proxyImagePinned says whether the image serve was given (--proxy-image or WARDYN_PROXY_IMAGE, "" when
// neither) was named on purpose, so the organisation's answer at connect must not replace it: it was
// passed as a flag, setup marked it WARDYN_PROXY_IMAGE_PINNED=1, or it is not this project's release
// image (a mirror) and not the image the organisation named at registration (identityImage, which a
// setup writes unmarked). An unmarked release image is what a setup before 0.9.3 derived, not a pin.
func proxyImagePinned(image, identityImage string, flagGiven bool, getenv func(string) string) bool {
	if image == "" {
		return false
	}
	if flagGiven || getenv("WARDYN_PROXY_IMAGE_PINNED") == "1" {
		return true
	}
	if image == identityImage {
		return false
	}
	tag, ok := strings.CutPrefix(image, releaseProxyRepo+":")
	return !(ok && releaseVersion.MatchString(tag))
}

// imageReleaseTag is the release version an image reference is tagged with, or "" for a digest-only
// reference, a development tag or anything else that is not X.Y.Z[-rc.N].
func imageReleaseTag(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") {
		return ""
	}
	if tag := ref[i+1:]; releaseVersion.MatchString(tag) {
		return tag
	}
	return ""
}

// warnPinnedProxyImageSkew says, at startup, when the pinned proxy image is a release other than this
// binary's own. Nothing else compares them: an older proxy refuses configuration fields a newer
// runner sends, so runs fail to start.
func warnPinnedProxyImageSkew(pinned, runnerVersion string) {
	tag := imageReleaseTag(pinned)
	if tag == "" || !releaseVersion.MatchString(runnerVersion) || tag == runnerVersion {
		return
	}
	slog.WarnContext(context.Background(), "the pinned proxy image is a different release than this runner; runs may fail to start",
		"pinned", pinned, "runner", runnerVersion, "fix", "run setup with --proxy-image set to the image the organisation names, or remove the pin (--proxy-image and WARDYN_PROXY_IMAGE_PINNED) to follow the organisation")
}

// followOrgProxyImage is the hook that takes the proxy image the organisation answers at each connect,
// so an upgraded organisation's image reaches this runner without a reinstall. A pinned image wins,
// and an unusable answer is ignored. current is the image already in use; set applies a new one to
// the runs started from then on. A pinned runner's hook never calls set: it warns, once for each
// distinct answer, when the organisation names a different release than the pinned image's.
func followOrgProxyImage(current string, pinned bool, set func(string)) func(string) {
	if pinned {
		warned := map[string]bool{}
		return func(answered string) {
			want, have := imageReleaseTag(answered), imageReleaseTag(current)
			if want == "" || have == "" || want == have || warned[answered] {
				return
			}
			warned[answered] = true
			slog.WarnContext(context.Background(), "the organisation names a different proxy release than the one this runner is pinned to; runs may fail to start",
				"pinned", current, "organisation", answered, "fix", "run setup with --proxy-image "+answered+", or remove the pin (--proxy-image and WARDYN_PROXY_IMAGE_PINNED) to follow the organisation")
		}
	}
	return func(answered string) {
		if answered == current {
			return
		}
		if !types.SafeImageRef(answered) {
			slog.WarnContext(context.Background(), "the organisation named a proxy image this runner cannot use; keeping the current one", "current", current)
			return
		}
		slog.InfoContext(context.Background(), "proxy image follows the organisation", "from", current, "to", answered)
		set(answered)
		current = answered
	}
}
