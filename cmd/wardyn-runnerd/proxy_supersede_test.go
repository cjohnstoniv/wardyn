// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// TestProxyImageSetterEndsASupersededProof: the organisation moves a runner off a mirror that cannot be reached, whose
// proof is read again in the background, to another image. Whatever that image is, through the setter that production
// calls, the old reads end and nothing they find later marks the caps. Eligibility for a content proof is decided by
// the test (the stamp that makes it true is the runner package's to set; runner.TestProxyImageNeedsContentProof covers
// the real rule); what is tested here is that the old proof ends before any eligibility return.
func TestProxyImageSetterEndsASupersededProof(t *testing.T) {
	hex := func(c string) string { return strings.Repeat(c, 64) }
	mirrorA := "mirror.example/team/wardyn-proxy@sha256:" + hex("a")
	mirrorB := "mirror.example/other/wardyn-proxy@sha256:" + hex("b")
	cases := []struct {
		name, next string
		needsProof bool // the next image is one a registry read can prove
	}{
		{"the release's tag", runner.ReleaseProxyRepo + ":0.11.0", false},
		{"a digest the stamp proves", runner.ReleaseProxyRepo + "@sha256:" + hex("c"), false},
		{"an image already proven by content", "mirror.example/proven/wardyn-proxy@sha256:" + hex("d"), false},
		{"no image", "", false},
		{"another mirror, reachable", mirrorB, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			down := map[string]bool{mirrorA: true}
			reads := map[string]int{}
			var provenCalls atomic.Int32
			oldNeeded, oldProve, oldRetry, oldVersion, oldManifests, oldArch := proofNeeded, proofProve, proofRetry, buildVersion, proofManifests, engineArch
			t.Cleanup(func() {
				proxyProver.Stop()
				proofNeeded, proofProve, proofRetry, buildVersion, proofManifests, engineArch = oldNeeded, oldProve, oldRetry, oldVersion, oldManifests, oldArch
			})
			buildVersion = func() string { return "0.11.0" }
			engineArch = func(context.Context) string { return "amd64" }
			proofManifests = func() runner.ManifestFetch { return nil }
			proofRetry = 3 * time.Millisecond
			proofNeeded = func(_, image string) bool { return image == mirrorA || (c.needsProof && image == c.next) }
			proofProve = func(_ context.Context, v, image, _ string, _ runner.ManifestFetch) (runner.ProxyProof, error) {
				mu.Lock()
				defer mu.Unlock()
				reads[image]++
				if down[image] {
					return runner.ProxyProof{}, &runner.ProxyProofError{Cause: runner.ProofCauseUnreachable, Detail: "connection refused"}
				}
				return runner.ProxyProof{Release: v, Rule: runner.ProofRuleConfigDigest}, nil
			}
			readsOf := func(image string) int { mu.Lock(); defer mu.Unlock(); return reads[image] }

			var image string
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			watch, apply := proxyImageSetter(ctx, func(s string) { image = s })
			watch(func() { provenCalls.Add(1) }) // every mark of the caps: the setter's own, and any proof's
			apply(mirrorA)
			deadline := time.Now().Add(5 * time.Second)
			for readsOf(mirrorA) < 3 && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}
			if readsOf(mirrorA) < 3 {
				t.Fatal("the unreachable mirror was not read again")
			}
			apply(c.next)
			if image != c.next {
				t.Fatalf("the driver's image is %q, want %q", image, c.next)
			}
			mu.Lock()
			down[mirrorA] = false // the old mirror comes back up
			mu.Unlock()
			settled := readsOf(mirrorA)
			time.Sleep(150 * time.Millisecond)
			if after := readsOf(mirrorA); after > settled+1 { // at most one read already under way
				t.Errorf("the old mirror was read %d more times after the runner moved off it", after-settled)
			}
			want := int32(2) // the setter marks the caps once per change
			if c.needsProof {
				want++ // and the new image's own proof, once
			}
			if got := provenCalls.Load(); got != want {
				t.Errorf("the caps were marked %d times, want %d (a late mark means the old proof was acted on)", got, want)
			}
		})
	}
}
