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
			watch, apply := proxyImageSetter(ctx, func() string { return image }, func(s string) { image = s })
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

// swapProofHooks stands in for the stamp, the engine and the registry for one test, and restores them.
func swapProofHooks(t *testing.T) {
	t.Helper()
	oldNeeded, oldProve, oldRetry, oldVersion, oldManifests, oldArch := proofNeeded, proofProve, proofRetry, buildVersion, proofManifests, engineArch
	t.Cleanup(func() {
		proxyProver.Stop()
		proofNeeded, proofProve, proofRetry, buildVersion, proofManifests, engineArch = oldNeeded, oldProve, oldRetry, oldVersion, oldManifests, oldArch
	})
	buildVersion = func() string { return "0.11.0" }
	proofManifests = func() runner.ManifestFetch { return nil }
	proofRetry = 3 * time.Millisecond
}

// TestProveProxyImageActsOnTheImageInUseNow: resendNetPol's startup call has read the image in use (O) and is asking
// the Docker engine for its architecture, which can take seconds, when the organisation moves the runner to X through
// the setter. The call that was waiting must act on X, the image in use, not on the O it first saw: X is read, and O
// is not read again.
func TestProveProxyImageActsOnTheImageInUseNow(t *testing.T) {
	hex := func(c string) string { return strings.Repeat(c, 64) }
	imgO, imgX := "mirror.example/old/wardyn-proxy@sha256:"+hex("a"), "mirror.example/new/wardyn-proxy@sha256:"+hex("b")
	swapProofHooks(t)
	var mu sync.Mutex
	reads := map[string]int{}
	readsOf := func(i string) int { mu.Lock(); defer mu.Unlock(); return reads[i] }
	var inUse atomic.Value
	inUse.Store(imgO)
	current := func() string { return inUse.Load().(string) }
	proofNeeded = func(_, image string) bool { return image != "" }
	proofProve = func(_ context.Context, _, image, _ string, _ runner.ManifestFetch) (runner.ProxyProof, error) {
		mu.Lock()
		defer mu.Unlock()
		reads[image]++
		return runner.ProxyProof{}, &runner.ProxyProofError{Cause: runner.ProofCauseUnreachable, Detail: "connection refused"}
	}
	var calls atomic.Int32
	first, release := make(chan struct{}), make(chan struct{})
	engineArch = func(context.Context) string {
		if calls.Add(1) == 1 {
			close(first)
			<-release // a slow `docker info`
		}
		return "amd64"
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	watch, apply := proxyImageSetter(ctx, current, func(s string) { inUse.Store(s) })
	watch(func() {})

	done := make(chan struct{})
	go func() { // production_caps.go resendNetPol
		proveProxyImage(ctx, current, "", func() {})
		close(done)
	}()
	<-first
	moved := make(chan struct{})
	go func() { apply(imgX); close(moved) }() // the organisation's answer, while the engine call is out
	time.Sleep(20 * time.Millisecond)
	close(release)
	<-done
	<-moved
	deadline := time.Now().Add(5 * time.Second)
	for readsOf(imgX) < 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if readsOf(imgX) < 3 {
		t.Fatalf("the image in use (X) was read %d times; the stale call took its proof away", readsOf(imgX))
	}
	time.Sleep(50 * time.Millisecond)
	o1 := readsOf(imgO)
	time.Sleep(100 * time.Millisecond)
	if o2 := readsOf(imgO); o2 > o1 {
		t.Errorf("the image the runner moved off (O) was read again: %d -> %d", o1, o2)
	}
}

// TestProveProxyImageKeepsTheProofThatJustProvedIt: a proof has read the registry and is about to mark the caps when a
// second caller finds the image proven (the proof is kept) and so needing none. That caller must not cancel the proof
// whose mark is still to come.
func TestProveProxyImageKeepsTheProofThatJustProvedIt(t *testing.T) {
	img := "mirror.example/team/wardyn-proxy@sha256:" + strings.Repeat("a", 64)
	swapProofHooks(t)
	var proven atomic.Bool
	proofNeeded = func(_, image string) bool { return image == img && !proven.Load() }
	gate := make(chan struct{})
	proofProve = func(_ context.Context, v, _, _ string, _ runner.ManifestFetch) (runner.ProxyProof, error) {
		<-gate
		proven.Store(true) // runner.recordProxyProof has kept it; the callback is still to run
		return runner.ProxyProof{Release: v, Rule: runner.ProofRuleConfigDigest}, nil
	}
	engineArch = func(context.Context) string { return "amd64" }
	var marks atomic.Int32
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	current := func() string { return img }
	proveProxyImage(ctx, current, "", func() { marks.Add(1) })
	time.Sleep(20 * time.Millisecond)
	proofNeeded = func(_, image string) bool { return false } // the second caller: nothing more to prove
	proveProxyImage(ctx, current, "", func() { marks.Add(1) })
	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for marks.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if marks.Load() != 1 {
		t.Errorf("the caps were marked %d times, want once: a second caller ended the proof before it marked them", marks.Load())
	}
}

// TestProveProxyImageReadsTheImageInsideTheLock: a caller's getter has loaded the image in use (O) and is held there
// when the organisation moves the runner to X. The caller was holding the lock, so X's step waits for it and decides
// last; X's proof is the one left reading. A getter read before the lock would let the caller start O's proof after X's
// and take it away.
func TestProveProxyImageReadsTheImageInsideTheLock(t *testing.T) {
	hex := func(c string) string { return strings.Repeat(c, 64) }
	imgO, imgX := "mirror.example/old/wardyn-proxy@sha256:"+hex("a"), "mirror.example/new/wardyn-proxy@sha256:"+hex("b")
	swapProofHooks(t)
	engineArch = func(context.Context) string { return "amd64" }
	var mu sync.Mutex
	reads := map[string]int{}
	readsOf := func(i string) int { mu.Lock(); defer mu.Unlock(); return reads[i] }
	proofNeeded = func(_, image string) bool { return image != "" }
	proofProve = func(_ context.Context, _, image, _ string, _ runner.ManifestFetch) (runner.ProxyProof, error) {
		mu.Lock()
		defer mu.Unlock()
		reads[image]++
		return runner.ProxyProof{}, &runner.ProxyProofError{Cause: runner.ProofCauseUnreachable, Detail: "connection refused"}
	}
	var inUse atomic.Value
	inUse.Store(imgO)
	current := func() string { return inUse.Load().(string) }
	loaded, release := make(chan struct{}), make(chan struct{})
	slow := func() string { // loads the image in use, then is held before it returns it
		v := current()
		close(loaded)
		<-release
		return v
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	watch, apply := proxyImageSetter(ctx, current, func(s string) { inUse.Store(s) })
	watch(func() {})

	done, moved := make(chan struct{}), make(chan struct{})
	go func() { proveProxyImage(ctx, slow, "", func() {}); close(done) }()
	<-loaded
	go func() { apply(imgX); close(moved) }()
	time.Sleep(30 * time.Millisecond)
	close(release)
	<-done
	<-moved
	deadline := time.Now().Add(5 * time.Second)
	for readsOf(imgX) < 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if readsOf(imgX) < 3 {
		t.Fatalf("the image in use (X) was read %d times: the caller that loaded O started its proof last", readsOf(imgX))
	}
	time.Sleep(50 * time.Millisecond)
	o1 := readsOf(imgO)
	time.Sleep(100 * time.Millisecond)
	if o2 := readsOf(imgO); o2 > o1 {
		t.Errorf("the image the runner moved off (O) was read again: %d -> %d", o1, o2)
	}
}
