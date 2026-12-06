// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
)

// The tests here do not run in parallel: they set releaseProxyDigests, releaseProxyConfigDigests and the kept proofs.

const proofVersion = "0.11.0-rc.13"

func dg(c string) string { return "sha256:" + strings.Repeat(c, 64) }

var (
	cfgAmd, cfgArm, cfgOther = dg("a"), dg("b"), dg("c")
	repushAmd, repushIdx     = dg("5"), dg("6")
)

// fakeRegistry is a registry that holds manifests by digest and counts the reads made of it.
type fakeRegistry struct {
	manifests map[string]ProxyManifest
	lie       map[string]string // digest asked for -> digest the registry claims
	err       error
	errMu     sync.Mutex // err changes while a proof goroutine reads it (setErr)
	reads     atomic.Int32
}

func (f *fakeRegistry) setErr(err error) {
	f.errMu.Lock()
	defer f.errMu.Unlock()
	f.err = err
}

func (f *fakeRegistry) fetch(_ context.Context, repo, digest string) (ProxyManifest, error) {
	f.reads.Add(1)
	f.errMu.Lock()
	err := f.err
	f.errMu.Unlock()
	if err != nil {
		return ProxyManifest{}, err
	}
	if repo != "mirror.example/team/wardyn-proxy" {
		return ProxyManifest{}, errors.New("no such repository " + repo)
	}
	m, ok := f.manifests[digest]
	if !ok {
		return ProxyManifest{}, errors.New("manifest unknown")
	}
	m.Digest = digest
	if l, ok := f.lie[digest]; ok {
		m.Digest = l
	}
	return m, nil
}

// stampedProof stamps the release's digests (index, amd64, arm64 manifests; amd64 and arm64 configs) for one test.
func stampedProof(t *testing.T) {
	t.Helper()
	oldD, oldC := releaseProxyDigests, releaseProxyConfigDigests
	t.Cleanup(func() { releaseProxyDigests, releaseProxyConfigDigests = oldD, oldC; ClearProxyProofs() })
	releaseProxyDigests = testIdx + "," + testAmd + "," + testArm
	releaseProxyConfigDigests = cfgAmd + "," + cfgArm
	ClearProxyProofs()
}

func proofCause(t *testing.T, err error) string {
	t.Helper()
	var pe *ProxyProofError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *ProxyProofError", err)
	}
	return pe.Cause
}

const mirrorRepo = "mirror.example/team/wardyn-proxy"

// kids lists index entries as "os/arch=digest" or "os/arch/variant=digest".
func kids(entries ...string) []ProxyChild {
	var out []ProxyChild
	for _, e := range entries {
		plat, d, _ := strings.Cut(e, "=")
		parts := strings.SplitN(plat, "/", 3)
		c := ProxyChild{Digest: d, Image: true}
		c.OS = parts[0]
		if len(parts) > 1 {
			c.Arch = parts[1]
		}
		if len(parts) > 2 {
			c.Variant = parts[2]
		}
		out = append(out, c)
	}
	return out
}

// TestProveProxyImage_ReleaseDigest: the release's own manifest digest is proven by the stamp, without a read.
func TestProveProxyImage_ReleaseDigest(t *testing.T) {
	stampedProof(t)
	reg := &fakeRegistry{}
	p, err := ProveProxyImage(context.Background(), proofVersion, mirrorRepo+"@"+testArm, "linux/arm64", reg.fetch)
	if err != nil || p.Rule != ProofRuleManifestDigest || p.Release != proofVersion || p.ManifestDigest != testArm {
		t.Fatalf("proof %+v, err %v; want the stamped manifest digest rule", p, err)
	}
	if reg.reads.Load() != 0 {
		t.Errorf("a stamped digest read the registry %d times", reg.reads.Load())
	}
	if p, err := ProveProxyImage(context.Background(), proofVersion, ReleaseProxyRepo+":"+proofVersion, "", nil); err != nil || p.Rule != ProofRuleTag || p.Tag != proofVersion {
		t.Errorf("release repository tag: proof %+v, err %v", p, err)
	}
}

// TestProveProxyImage_RepushedCopy: a mirror that pulled one platform and pushed it again has another manifest digest
// and the release's config, and is proven by it, in the gates too. A copy pushed as an index of that one image is too.
func TestProveProxyImage_RepushedCopy(t *testing.T) {
	stampedProof(t)
	reg := &fakeRegistry{manifests: map[string]ProxyManifest{
		repushAmd: {Config: cfgAmd},
		repushIdx: {Children: kids("linux/amd64=" + repushAmd)},
	}}
	for _, c := range []struct{ name, digest, config string }{
		{"single image manifest", repushAmd, cfgAmd},
		{"index of one image", repushIdx, cfgAmd},
	} {
		ClearProxyProofs()
		image := mirrorRepo + ":0.11.0-rc.13@" + c.digest
		if ProxyImageLoads(proofVersion, image, proofVersion) || RunInputsProxyImage(proofVersion, image) {
			t.Fatalf("%s: proven before any read", c.name)
		}
		p, err := ProveProxyImage(context.Background(), proofVersion, image, "linux/amd64", reg.fetch)
		if err != nil || p.Rule != ProofRuleConfigDigest || p.ManifestDigest != c.digest || p.ConfigDigest != c.config || p.Release != proofVersion {
			t.Fatalf("%s: proof %+v, err %v", c.name, p, err)
		}
		if !ProxyImageLoads(proofVersion, image, proofVersion) || !RunInputsProxyImage(proofVersion, image) {
			t.Errorf("%s: proven by content but a gate still refuses it", c.name)
		}
		if ProxyImageLoads(proofVersion, image, "0.12.0") || RunInputsProxyImage("0.11.1", image) {
			t.Errorf("%s: a proof for %s counted for another release", c.name, proofVersion)
		}
		if ProxyImageLoads(proofVersion, mirrorRepo+"@"+repushIdx+"x", proofVersion) || ProxyImageLoads(proofVersion, mirrorRepo+":0.11.0-rc.13", proofVersion) {
			t.Errorf("%s: the proof reached another image", c.name)
		}
	}
}

// TestProveProxyImage_Refused: content that is not the release's, a tag, an unreachable registry and an unusable
// index are refused with a named cause, keep no proof and leave the gates refusing.
func TestProveProxyImage_Refused(t *testing.T) {
	other := dg("7")
	many := make([]ProxyChild, maxProxyIndexEntries+1)
	for i := range many {
		many[i] = ProxyChild{Digest: repushAmd, OS: "linux", Arch: "amd64"}
	}
	cases := []struct {
		name, image, cause string
		reg                *fakeRegistry
		reads              int32
	}{
		{"different config", mirrorRepo + "@" + other, ProofCauseNotRelease,
			&fakeRegistry{manifests: map[string]ProxyManifest{other: {Digest: other, Config: cfgOther}}}, 1},
		{"index with one release image and one other", mirrorRepo + "@" + repushIdx, ProofCauseNotRelease,
			&fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {Children: kids("linux/amd64="+repushAmd, "linux/arm64="+other)},
				repushAmd: {Config: cfgAmd}, other: {Config: cfgOther}}}, 3},
		{"tag only", mirrorRepo + ":0.11.0-rc.13", ProofCauseTagOnly, &fakeRegistry{}, 0},
		{"registry unreachable", mirrorRepo + "@" + other, ProofCauseUnreachable, &fakeRegistry{err: errors.New("dial tcp: i/o timeout")}, 1},
		{"index entry unreachable", mirrorRepo + "@" + repushIdx, ProofCauseUnreachable,
			&fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {Children: kids("linux/amd64=" + other)}}}, 2},
		{"empty index", mirrorRepo + "@" + repushIdx, ProofCauseUnreadable,
			&fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {}}}, 1},
		{"index too long", mirrorRepo + "@" + repushIdx, ProofCauseUnreadable,
			&fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {Children: many}}}, 1},
		{"index inside an index", mirrorRepo + "@" + repushIdx, ProofCauseUnreadable,
			&fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {Children: kids("linux/amd64=" + other)}, other: {Children: kids("linux/amd64=" + repushAmd)}}}, 2},
		{"a config digest is not a manifest digest", mirrorRepo + "@" + cfgAmd, ProofCauseUnreachable, &fakeRegistry{}, 1},
	}
	for _, c := range cases {
		stampedProof(t)
		_, err := ProveProxyImage(context.Background(), proofVersion, c.image, "", c.reg.fetch)
		if err == nil || proofCause(t, err) != c.cause {
			t.Errorf("%s: err = %v, want cause %s", c.name, err, c.cause)
		}
		if n := c.reg.reads.Load(); n != c.reads {
			t.Errorf("%s: %d registry reads, want %d", c.name, n, c.reads)
		}
		if ProxyImageLoads(proofVersion, c.image, proofVersion) || RunInputsProxyImage(proofVersion, c.image) {
			t.Errorf("%s: a refused image passes a gate", c.name)
		}
	}
}

// TestProveProxyImage_DevelopmentBuild: a build nothing was stamped into, or a development version, proves nothing by
// content and reads nothing.
func TestProveProxyImage_DevelopmentBuild(t *testing.T) {
	reg := &fakeRegistry{manifests: map[string]ProxyManifest{repushAmd: {Config: cfgAmd}}}
	image := mirrorRepo + "@" + repushAmd
	for name, v := range map[string]string{"unstamped": proofVersion, "development version": "0.11.0-rc.13+abc123"} {
		t.Run(name, func(t *testing.T) {
			stampedProof(t)
			if name == "unstamped" {
				releaseProxyDigests, releaseProxyConfigDigests = "", ""
			}
			_, err := ProveProxyImage(context.Background(), v, image, "linux/amd64", reg.fetch)
			if err == nil || proofCause(t, err) != ProofCauseNotStamped {
				t.Errorf("err = %v, want cause %s", err, ProofCauseNotStamped)
			}
			if ProxyImageLoads(v, image, v) || RunInputsProxyImage(v, image) || ProxyImageNeedsContentProof(v, image) && name == "unstamped" {
				t.Error("a build that proves nothing passed a gate or asked for a proof")
			}
			StartProxyProof(context.Background(), ProxyProofWatch{Version: v, Image: image, Fetch: reg.fetch})
		})
	}
	if reg.reads.Load() != 0 {
		t.Errorf("%d registry reads by a build that proves nothing", reg.reads.Load())
	}
}

// TestStartProxyProof_RetriesAnUnreachableRegistry: the first read fails, the registry then answers, and the proof is
// kept and announced once; a refusal that reading again cannot change is not read again.
func TestStartProxyProof_RetriesAnUnreachableRegistry(t *testing.T) {
	stampedProof(t)
	reg := &fakeRegistry{err: errors.New("connection refused"), manifests: map[string]ProxyManifest{repushAmd: {Config: cfgAmd}}}
	image := mirrorRepo + "@" + repushAmd
	proven := make(chan struct{}, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartProxyProof(ctx, ProxyProofWatch{Version: proofVersion, Image: image, Fetch: reg.fetch, Retry: time.Millisecond, OnProven: func() { proven <- struct{}{} }})
	if ProxyImageLoads(proofVersion, image, proofVersion) {
		t.Fatal("proven while the registry was unreachable")
	}
	reg.setErr(nil)
	select {
	case <-proven:
	case <-time.After(5 * time.Second):
		t.Fatal("the registry answered and the image stayed unproven")
	}
	if !ProxyImageLoads(proofVersion, image, proofVersion) {
		t.Error("proof announced but not kept")
	}
	time.Sleep(20 * time.Millisecond)
	if len(proven) != 0 {
		t.Error("the proof was announced twice")
	}

	refused := &fakeRegistry{manifests: map[string]ProxyManifest{repushIdx: {Config: cfgOther}}}
	StartProxyProof(ctx, ProxyProofWatch{Version: proofVersion, Image: mirrorRepo + "@" + repushIdx, Fetch: refused.fetch, Retry: time.Millisecond})
	time.Sleep(20 * time.Millisecond)
	if n := refused.reads.Load(); n != 1 {
		t.Errorf("a refusal reading again cannot change was read %d times", n)
	}
}

// TestProxyImageNeedsContentProof pins when a registry read could still prove an image.
func TestProxyImageNeedsContentProof(t *testing.T) {
	stampedProof(t)
	cases := []struct {
		image string
		want  bool
	}{
		{mirrorRepo + "@" + repushAmd, true},
		{mirrorRepo + ":1@" + repushAmd, true},
		{mirrorRepo + "@" + testArm, false}, // the stamp already proves it
		{mirrorRepo + ":0.11.0-rc.13", false},
		{mirrorRepo + "@sha256:abc", false},
		{"", false},
	}
	for _, c := range cases {
		if got := ProxyImageNeedsContentProof(proofVersion, c.image); got != c.want {
			t.Errorf("ProxyImageNeedsContentProof(%q) = %v, want %v", c.image, got, c.want)
		}
	}
}

// TestProveProxyImage_Platform: an index is proven whole. Every runnable entry must hold a stamped config, because a
// runtime's own platform matching (an arm64 variant fallback, say) may pick any of them, and the node's platform, when
// known, must be listed. A platform twice with its variant included, or an entry with none, is refused. Not the
// computer running this binary's platform.
func TestProveProxyImage_Platform(t *testing.T) {
	other := dg("7")
	idx := func(entries ...string) *fakeRegistry {
		return &fakeRegistry{manifests: map[string]ProxyManifest{
			repushIdx: {Children: kids(entries...)},
			repushAmd: {Config: cfgAmd}, repushArm(): {Config: cfgArm}, other: {Config: cfgOther},
		}}
	}
	both := idx("linux/amd64="+repushAmd, "linux/arm64="+repushArm()) // every entry is the release's
	mixed := idx("linux/amd64="+repushAmd, "linux/arm64="+other)      // amd64 is the release's, arm64 is not
	flipped := idx("linux/amd64="+other, "linux/arm64="+repushArm())  // the reverse
	variants := idx("linux/arm64/v8="+repushArm(), "linux/arm64/v9="+other)
	cases := []struct {
		name, platform, cause string
		reg                   *fakeRegistry
	}{
		{"every entry is the release's, node amd64", "linux/amd64", "", both},
		{"every entry is the release's, node arm64", "linux/arm64", "", both},
		{"every entry is the release's, node unknown", "", "", both},
		{"one entry is not: node is the release's one", "linux/amd64", ProofCauseNotRelease, mixed},
		{"one entry is not: node is the other one", "linux/arm64", ProofCauseNotRelease, mixed},
		{"one entry is not: node unknown", "", ProofCauseNotRelease, mixed},
		{"the reverse, node amd64", "linux/amd64", ProofCauseNotRelease, flipped},
		{"the reverse, node arm64", "linux/arm64", ProofCauseNotRelease, flipped},
		{"an arm64 variant a runtime could fall back to is not the release's", "linux/arm64", ProofCauseNotRelease, variants},
		{"two arm64 variants, both the release's", "linux/arm64", "", idx("linux/arm64/v8="+repushArm(), "linux/arm64/v9="+repushAmd)},
		{"the node's platform is not listed", "linux/s390x", ProofCausePlatform, both},
		{"an entry for another os only", "linux/amd64", ProofCausePlatform, idx("windows/amd64=" + repushAmd)},
		{"a platform twice", "linux/amd64", ProofCauseAmbiguous, idx("linux/amd64="+repushAmd, "linux/amd64="+repushArm())},
		{"a platform twice, node unknown", "", ProofCauseAmbiguous, idx("linux/amd64="+repushAmd, "linux/amd64="+repushArm())},
		{"a platform and variant twice", "linux/arm64", ProofCauseAmbiguous, idx("linux/arm64/v8="+repushArm(), "linux/arm64/v8="+repushAmd)},
		{"an entry with no platform", "", ProofCauseUnreadable, idx("=" + repushAmd)},
	}
	for _, c := range cases {
		stampedProof(t)
		p, err := ProveProxyImage(context.Background(), proofVersion, mirrorRepo+"@"+repushIdx, c.platform, c.reg.fetch)
		if c.cause == "" {
			if err != nil || p.Platform != c.platform || p.Rule != ProofRuleConfigDigest {
				t.Errorf("%s: proof %+v, err %v", c.name, p, err)
			}
			if ProxyImageProven(proofVersion, mirrorRepo+"@"+repushIdx) != proofVersion {
				t.Errorf("%s: proven, yet nothing was kept", c.name)
			}
			continue
		}
		if err == nil || proofCause(t, err) != c.cause {
			t.Errorf("%s: err = %v, want cause %s", c.name, err, c.cause)
		}
		if ProxyImageLoads(proofVersion, mirrorRepo+"@"+repushIdx, proofVersion) {
			t.Errorf("%s: refused, yet a gate passes it", c.name)
		}
	}
}

func repushArm() string { return dg("8") }

// TestProveProxyImage_RegistryAnswerIsChecked: a registry that answers with a manifest of another digest than the one
// asked for, for the image or for an index entry, proves nothing.
func TestProveProxyImage_RegistryAnswerIsChecked(t *testing.T) {
	for name, lie := range map[string]map[string]string{
		"the image": {repushIdx: repushAmd},
		"an entry":  {repushAmd: dg("9")},
	} {
		stampedProof(t)
		reg := &fakeRegistry{lie: lie, manifests: map[string]ProxyManifest{
			repushIdx: {Children: kids("linux/amd64=" + repushAmd)}, repushAmd: {Config: cfgAmd},
		}}
		_, err := ProveProxyImage(context.Background(), proofVersion, mirrorRepo+"@"+repushIdx, "linux/amd64", reg.fetch)
		if err == nil || proofCause(t, err) != ProofCauseUnreadable {
			t.Errorf("a registry that lied about %s: err = %v, want cause %s", name, err, ProofCauseUnreadable)
		}
		if ProxyImageLoads(proofVersion, mirrorRepo+"@"+repushIdx, proofVersion) {
			t.Errorf("a registry that lied about %s: a gate passes the image", name)
		}
	}
}

// proofAttempts wraps a proof watch's attempts so a test can end them: after end returns no attempt is running and
// none starts, so the shared stamped digests are not read by a goroutine the test no longer waits on.
type proofAttempts struct {
	mu     sync.Mutex
	closed bool
	live   sync.WaitGroup
}

func (p *proofAttempts) prove(ctx context.Context, v, image, platform string, fetch ManifestFetch) (ProxyProof, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ProxyProof{}, errors.New("the test ended the proof attempts")
	}
	p.live.Add(1)
	p.mu.Unlock()
	defer p.live.Done()
	return ProveProxyImage(ctx, v, image, platform, fetch)
}

func (p *proofAttempts) end() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.live.Wait()
}

// TestProveProxyImage_ReadErrors: what a registry client's error says about reading again. A body that is not JSON, a
// body over its bound, bytes that are not the digest asked for and a target the client will not contact (loopback,
// link-local) are the same on every read: manifest_unusable, read once. A 404, a 401 and a transport error can change:
// registry_unreachable, read again.
func TestProveProxyImage_ReadErrors(t *testing.T) {
	_, jsonErr := imageadmit.ParseManifest([]byte("<html>not a manifest"), "application/vnd.oci.image.manifest.v1+json", "")
	if jsonErr == nil {
		t.Fatal("a body that is not JSON was parsed")
	}
	cases := []struct {
		name, cause string
		err         error
	}{
		{"a body that is not JSON", ProofCauseUnreadable, jsonErr},
		{"a body over its bound", ProofCauseUnreadable, fmt.Errorf("%w: more than 4194304 bytes from mirror.example", imageadmit.ErrTooLarge)},
		{"bytes that are not the digest asked for", ProofCauseUnreadable, fmt.Errorf("%w: the bytes are another digest", imageadmit.ErrDigestMismatch)},
		{"a loopback or link-local mirror", ProofCauseUnreadable, &imageadmit.Unavailable{Cause: imageadmit.CauseRefused, Registry: "127.0.0.1:5000", Err: imageadmit.ErrRefusedTarget}},
		{"a 404", ProofCauseUnreachable, errors.New("manifest unknown: 404")},
		{"a 401", ProofCauseUnreachable, &imageadmit.Unavailable{Cause: imageadmit.CauseUnauthorized, Registry: "mirror.example"}},
		{"a transport error", ProofCauseUnreachable, &imageadmit.Unavailable{Cause: imageadmit.CauseUnreachable, Registry: "mirror.example", Err: errors.New("connection refused")}},
		{"a timeout", ProofCauseUnreachable, &imageadmit.Unavailable{Cause: imageadmit.CauseTimeout, Registry: "mirror.example"}},
	}
	image := mirrorRepo + "@" + repushIdx
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stampedProof(t)
			var reads atomic.Int32
			fetch := func(context.Context, string, string) (ProxyManifest, error) {
				reads.Add(1)
				return ProxyManifest{}, c.err
			}
			if _, err := ProveProxyImage(context.Background(), proofVersion, image, "linux/amd64", fetch); err == nil || proofCause(t, err) != c.cause {
				t.Errorf("err = %v, want cause %s", err, c.cause)
			}
			retry := c.cause == ProofCauseUnreachable
			// The decision itself: one attempt says whether another read could help, with no goroutine and no wait.
			reads.Store(0)
			w := ProxyProofWatch{Version: proofVersion, Image: image, Fetch: fetch, Retry: 2 * time.Millisecond}
			if got := proofAttemptFor(context.Background(), w)(); got != retry || reads.Load() != 1 {
				t.Errorf("one attempt: retry = %v after %d reads, want %v after 1", got, reads.Load(), retry)
			}
			// The start the runner makes. The cleanup is registered after stampedProof's, so it runs first, on a pass
			// that fails as on one that passes: the retry goroutine is over before the shared digests are put back.
			reads.Store(0)
			ctx, stop := context.WithCancel(context.Background())
			var attempts proofAttempts
			t.Cleanup(func() {
				stop()
				attempts.end()
			})
			w.Prove = attempts.prove
			StartProxyProof(ctx, w)
			if retry {
				eventually(t, "the registry to be read again", func() bool { return reads.Load() > 1 })
			} else if reads.Load() != 1 {
				t.Errorf("a refusal that reading again cannot change was read %d times at the start, want 1", reads.Load())
			}
		})
	}
}
