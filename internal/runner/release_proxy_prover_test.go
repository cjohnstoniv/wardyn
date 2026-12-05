// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// registryOf is a fetch that reads count[digest] times and answers per its table: a digest in down is unreachable.
type registryOf struct {
	mu    sync.Mutex
	down  map[string]bool
	reads map[string]int
	held  map[string]ProxyManifest
}

func (r *registryOf) fetch(_ context.Context, _, digest string) (ProxyManifest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads[digest]++
	if r.down[digest] {
		return ProxyManifest{}, errors.New("connection refused")
	}
	m := r.held[digest]
	m.Digest = digest
	return m, nil
}

func (r *registryOf) readsOf(digest string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads[digest]
}

func (r *registryOf) set(digest string, down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down[digest] = down
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// TestProxyProver_SupersededMirror: the mirror of image A is unreachable and is read again in the background; the
// organisation then moves the runner to image B, which is reachable. B is proven and its caps are marked; A is not
// read again, and A's mirror coming back up later changes nothing.
func TestProxyProver_SupersededMirror(t *testing.T) {
	stampedProof(t)
	dgA, dgB := dg("4"), repushAmd
	imgA, imgB := mirrorRepo+"@"+dgA, mirrorRepo+"@"+dgB
	reg := &registryOf{down: map[string]bool{dgA: true}, reads: map[string]int{}, held: map[string]ProxyManifest{dgA: {Config: cfgAmd}, dgB: {Config: cfgAmd}}}
	var provenA, provenB atomic.Int32
	var p ProxyProver
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	watch := func(image string, n *atomic.Int32) ProxyProofWatch {
		return ProxyProofWatch{Version: proofVersion, Image: image, Fetch: reg.fetch, Retry: 5 * time.Millisecond, OnProven: func() { n.Add(1) }}
	}

	p.Start(ctx, watch(imgA, &provenA))
	eventually(t, "A is read again while unreachable", func() bool { return reg.readsOf(dgA) >= 3 })
	p.Start(ctx, watch(imgA, &provenA)) // the same image again (the caps resend) starts nothing new
	p.Start(ctx, watch(imgB, &provenB))
	eventually(t, "B is proven and its caps marked", func() bool { return provenB.Load() == 1 && ProxyImageProven(proofVersion, imgB) == proofVersion })

	reg.set(dgA, false) // A's mirror comes back; the loop that was reading it has ended
	settled := reg.readsOf(dgA)
	time.Sleep(150 * time.Millisecond)
	if after := reg.readsOf(dgA); after > settled+1 { // at most one read that was already under way
		t.Errorf("the superseded image was read %d more times after it was replaced", after-settled)
	}
	if provenA.Load() != 0 || ProxyImageProven(proofVersion, imgA) != "" {
		t.Errorf("the superseded image was acted on: caps marked %d times, proven %q", provenA.Load(), ProxyImageProven(proofVersion, imgA))
	}
	if provenB.Load() != 1 {
		t.Errorf("B's caps were marked %d times, want once", provenB.Load())
	}
}

// TestProxyProver_NoStaleMark: a proof that finds its answer after the image was replaced does not mark the caps. The
// read of A is held open, B replaces A, and A's read then returns the release's config.
func TestProxyProver_NoStaleMark(t *testing.T) {
	stampedProof(t)
	dgA, dgB := dg("4"), repushAmd
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	fetch := func(ctx context.Context, _, digest string) (ProxyManifest, error) {
		if digest == dgA {
			once.Do(func() { close(started) })
			<-release
		}
		return ProxyManifest{Digest: digest, Config: cfgAmd}, nil
	}
	var provenA, provenB atomic.Int32
	var p ProxyProver
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	p.Start(ctx, ProxyProofWatch{Version: proofVersion, Image: mirrorRepo + "@" + dgA, Fetch: fetch, OnProven: func() { provenA.Add(1) }})
	<-started
	p.Start(ctx, ProxyProofWatch{Version: proofVersion, Image: mirrorRepo + "@" + dgB, Fetch: fetch, OnProven: func() { provenB.Add(1) }})
	eventually(t, "B proven", func() bool { return provenB.Load() == 1 })
	close(release)
	time.Sleep(100 * time.Millisecond)
	if provenA.Load() != 0 {
		t.Errorf("the replaced image's late answer marked the caps %d times", provenA.Load())
	}
	// The late answer is a true statement about exactly that image string, which is what the proof is kept under, so
	// keeping it is correct: it changes nothing for the image now in use, and holds if the runner returns to it.
	if ProxyImageProven(proofVersion, mirrorRepo+"@"+dgA) != proofVersion {
		t.Error("a late proof of the replaced image was not kept under that image")
	}
}

// TestProxyProver_EndsWithTheRunner: the runner's own context ends every read of an unreachable registry.
func TestProxyProver_EndsWithTheRunner(t *testing.T) {
	stampedProof(t)
	dgA := dg("4")
	reg := &registryOf{down: map[string]bool{dgA: true}, reads: map[string]int{}}
	var p ProxyProver
	ctx, stop := context.WithCancel(context.Background())
	p.Start(ctx, ProxyProofWatch{Version: proofVersion, Image: mirrorRepo + "@" + dgA, Fetch: reg.fetch, Retry: 5 * time.Millisecond})
	eventually(t, "reading again", func() bool { return reg.readsOf(dgA) >= 3 })
	stop()
	time.Sleep(50 * time.Millisecond)
	settled := reg.readsOf(dgA)
	time.Sleep(100 * time.Millisecond)
	if after := reg.readsOf(dgA); after != settled {
		t.Errorf("reads went on after the runner's context ended: %d then %d", settled, after)
	}
}
