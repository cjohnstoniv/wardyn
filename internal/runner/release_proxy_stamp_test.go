// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"os"
	"strings"
	"testing"
)

// The stamp is set here the way the release sets it: the two string variables the build's -ldflags -X write, which stay
// unexported (stampedProof, release_proxy_content_test.go).

// adoSignInFloor is internal/api's adoAzureCLIRelease: the first release whose proxy image reads ado_grant.cli_tenant_id.
const adoSignInFloor = "0.11.0-rc.12"

// TestServerGivesAnADORunItsSignInOnAPinnedMirror runs what the server runs for an Azure DevOps run on its own proxy
// image: wardynd proves the configured image (cmd/wardynd startProxyProof, runner.StartProxyProof), then
// adoCLIDoorLoads (internal/api/runs_dispatch_ado_azure_cli.go) asks runner.ProxyImageLoads with the server's version, that
// image and the sign-in's floor. A mirror that pushed one platform again under a new manifest digest gets the sign-in
// once its config is proven; the same image before the proof, a tag, and an image built from other content do not.
func TestServerGivesAnADORunItsSignInOnAPinnedMirror(t *testing.T) {
	stampedProof(t)
	reg := &fakeRegistry{manifests: map[string]ProxyManifest{
		repushAmd: {Config: cfgAmd},                             // the release's amd64 image, pushed again
		repushIdx: {Children: kids("linux/amd64=" + repushAmd)}, // an index of just that image
		dg("7"):   {Config: cfgOther},                           // the same repository, other content
	}}
	loads := func(image string) bool { return ProxyImageLoads(proofVersion, image, adoSignInFloor) }
	pinned, rebuilt, tagged := mirrorRepo+"@"+repushIdx, mirrorRepo+"@"+dg("7"), mirrorRepo+":"+proofVersion
	if loads(pinned) {
		t.Fatal("the mirror's copy gave the sign-in before anything proved it")
	}
	for _, image := range []string{pinned, rebuilt, tagged} {
		// The server cannot know which node pulls the image: the platform is unknown, so every entry must be the release's.
		StartProxyProof(context.Background(), ProxyProofWatch{Version: proofVersion, Image: image, Fetch: reg.fetch})
	}
	if !loads(pinned) {
		t.Error("a digest-pinned mirror copy with the release's image config did not give an ADO run its sign-in")
	}
	if loads(rebuilt) {
		t.Error("an image built from other content gave an ADO run its sign-in")
	}
	if loads(tagged) {
		t.Error("a mirror's tag gave an ADO run its sign-in")
	}
	if ProxyImageLoads(proofVersion, pinned, "0.12.0") {
		t.Error("the proof of this release's image counted for a later release's floor")
	}
}

// TestServerStampProvesOnlyTheProxyImagesOwnDigests: wardynd, stamped with the release's proxy image digests, proves the
// released proxy image pinned by any of its manifest digests (what egress.tls.post_quantum: require asks of the server
// through ProxyImageLoads); the same image on a build that was not stamped is not proven; and a digest that is not the
// proxy image's own (an image config's, another component's) proves nothing.
func TestServerStampProvesOnlyTheProxyImagesOwnDigests(t *testing.T) {
	stampedProof(t)
	pq := "0.11.0-rc.12"
	for _, d := range []string{testIdx, testAmd, testArm} {
		image := ReleaseProxyRepo + "@" + d
		if !ProxyImageLoads(proofVersion, image, pq) || ProxyImageProven(proofVersion, image) != proofVersion {
			t.Errorf("the released proxy image %s was not proven by the stamp", image)
		}
	}
	for name, d := range map[string]string{"an image config's digest": cfgAmd, "another component's digest": dg("e")} {
		if image := ReleaseProxyRepo + "@" + d; ProxyImageLoads(proofVersion, image, pq) || ProxyImageProven(proofVersion, image) != "" {
			t.Errorf("%s proved the proxy image", name)
		}
		if !ProxyImageNeedsContentProof(proofVersion, ReleaseProxyRepo+"@"+d) {
			t.Errorf("%s is not left to a registry read", name)
		}
	}
	releaseProxyDigests, releaseProxyConfigDigests = "", ""
	ClearProxyProofs()
	if image := ReleaseProxyRepo + "@" + testIdx; ProxyImageLoads(proofVersion, image, pq) {
		t.Error("a build with no stamp proved the proxy image by digest")
	}
}

// TestLdflagsStampLands is the check that the names the Dockerfiles and release.yml pass to -ldflags -X are these
// variables: CI-less, run with the stamp on the go test command line, as in the lane's CHECKS:
//
//	go test ./internal/runner -run TestLdflagsStampLands -count=1 \
//	  -ldflags "-X github.com/cjohnstoniv/wardyn/internal/runner.releaseProxyDigests=<d1>,<d2>,<d3> \
//	  -X github.com/cjohnstoniv/wardyn/internal/runner.releaseProxyConfigDigests=<c1>,<c2>" with EXPECT_PROXY_STAMP=<d1>,<d2>,<d3>
//
// It skips without EXPECT_PROXY_STAMP, which names the digests the build was given.
func TestLdflagsStampLands(t *testing.T) {
	want := os.Getenv("EXPECT_PROXY_STAMP")
	if want == "" {
		t.Skip("EXPECT_PROXY_STAMP is not set: no stamp on this command line")
	}
	if got := strings.Join(ReleaseProxyDigests(), ","); got != want {
		t.Errorf("ReleaseProxyDigests() = %q, want the stamp %q", got, want)
	}
	if got := ReleaseProxyConfigDigests(); len(got) != 2 {
		t.Errorf("ReleaseProxyConfigDigests() = %q, want the two stamped configs", got)
	}
}
