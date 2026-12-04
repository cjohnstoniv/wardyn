// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
)

// A mirror that pulls the release proxy image and pushes it again may write a new manifest: another digest for the
// same layers and settings. The image config digest survives that, so a copy pinned by digest is the release's when
// its config is one this build was stamped with (releaseProxyConfigDigests). The registry read that shows it is made
// once (ProveProxyImage, StartProxyProof) and its result is kept (ProxyImageProven), so the predicates every gate
// calls stay free of I/O.

// Rules that prove a release proxy image, as ProxyProof.Rule names them.
const (
	ProofRuleTag            = "release_tag"
	ProofRuleManifestDigest = "stamped_manifest_digest"
	ProofRuleConfigDigest   = "stamped_config_digest"
)

// Causes of a proxy image that content did not prove, as ProxyProofError.Cause names them.
const (
	ProofCauseNotStamped  = "build_not_stamped"    // a development build, or one the release workflow did not stamp
	ProofCauseTagOnly     = "tag_only"             // a tag is mutable: only a digest names content
	ProofCauseUnreachable = "registry_unreachable" // the manifest could not be read; the image stays unproven
	ProofCauseNotRelease  = "config_not_release"   // the image's config is not one the release's proxy image has
	ProofCauseUnreadable  = "manifest_unusable"    // a manifest or index of a shape this check does not accept
	ProofCausePlatform    = "platform_missing"     // the index has no image for the platform that pulls it
	ProofCauseAmbiguous   = "platform_ambiguous"   // the index has several images for that platform
	ProofCauseNoReader    = "no_registry_client"   // nothing to read the manifest with
	maxProxyIndexEntries  = 8                      // images one index may list and still be checked
	proofAttempt          = 30 * time.Second       // one registry read
	proofRetryFirst       = time.Minute            // first wait before reading again after an unreachable registry
	proofRetryMax         = 10 * time.Minute       // longest wait between reads
)

// ProxyProofError is why an image was not proven by content, with a stable Cause for logs and tests.
type ProxyProofError struct{ Cause, Detail string }

func (e *ProxyProofError) Error() string {
	return "proxy image not proven (" + e.Cause + "): " + e.Detail
}

// ProxyManifest is what a proof reads of one manifest or index: an image manifest names its config digest; an index
// lists the image manifests it holds (an attestation entry is left out), and names no config.
type ProxyManifest struct {
	Digest   string
	Config   string
	Children []ProxyChild
}

// ProxyChild is an entry of an index, with the platform the index says it is for ("" when it says none). Image is
// whether its media type is an image manifest's; Attestation is true only for an entry positively recognised as an
// attestation about an image (see imageadmit.IndexEntry), which no platform pulls.
type ProxyChild struct {
	Digest, OS, Arch, Variant string
	Image, Attestation        bool
}

// ManifestFetch reads the manifest or index repo (a repository without tag or digest) holds at digest, never a layer.
// The digest it returns is the one the bytes hash to.
type ManifestFetch func(ctx context.Context, repo, digest string) (ProxyManifest, error)

// ProxyProof says which rule proved a proxy image, and the digests it was shown by.
type ProxyProof struct {
	Release, Rule  string
	Tag            string // ProofRuleTag
	ManifestDigest string // the image's manifest or index digest, for the digest rules
	ConfigDigest   string // ProofRuleConfigDigest: the release config digest(s) the image holds, comma separated
	Platform       string // ProofRuleConfigDigest: the platform the index had to list ("" when the node is not known); the proof covers every image it lists, so it is kept for the whole image
}

// Fields are the proof as log attributes.
func (p ProxyProof) Fields() []any {
	f := []any{"release", p.Release, "rule", p.Rule}
	if p.Tag != "" {
		f = append(f, "tag", p.Tag)
	}
	if p.ManifestDigest != "" {
		f = append(f, "manifest_digest", p.ManifestDigest)
	}
	if p.ConfigDigest != "" {
		f = append(f, "config_digest", p.ConfigDigest, "platform", cmp.Or(p.Platform, "all"))
	}
	return f
}

var proxyProofs = struct {
	sync.Mutex
	byImage map[string]ProxyProof
}{byImage: map[string]ProxyProof{}}

// ClearProxyProofs forgets every proof kept by content, for a test.
func ClearProxyProofs() {
	proxyProofs.Lock()
	defer proxyProofs.Unlock()
	clear(proxyProofs.byImage)
}

func recordProxyProof(image string, p ProxyProof) {
	proxyProofs.Lock()
	defer proxyProofs.Unlock()
	proxyProofs.byImage[image] = p
}

func recordedProxyProof(image string) (ProxyProof, bool) {
	proxyProofs.Lock()
	defer proxyProofs.Unlock()
	p, ok := proxyProofs.byImage[image]
	return p, ok
}

// ProxyImageProven is the release whose published proxy image image provably is, or "" when nothing proves one: the
// rules of ProxyImageRelease, or a content proof ProveProxyImage kept for this exact image string. The stamped config
// digests belong to build v, so a kept proof is v's.
func ProxyImageProven(v, image string) string {
	if r := ProxyImageRelease(v, ReleaseProxyDigests(), image); r != "" {
		return r
	}
	if p, ok := recordedProxyProof(image); ok && ReleaseVersion.MatchString(v) && p.Release == v {
		return v
	}
	return ""
}

// ProxyImageNeedsContentProof is whether image can still be proven by a registry read: this build holds config
// digests and image is pinned to a digest, and nothing else proves it.
func ProxyImageNeedsContentProof(v, image string) bool {
	_, digest, pinned := strings.Cut(image, "@")
	return pinned && proxyDigestRE.MatchString(digest) && ReleaseVersion.MatchString(v) &&
		len(ReleaseProxyConfigDigests()) > 0 && ProxyImageProven(v, image) == ""
}

// ProveProxyImage proves image is release v's proxy image, by the first rule that holds: the release repository's tag,
// a stamped manifest or index digest, or a digest pinned image whose config digest, read through fetch, is one this
// build was stamped with. platform is the one the image will be pulled on ("linux/arm64": the runner's engine or its
// node, never the host this binary happens to run on), or "" when the node is not known. For an index every runnable
// entry is read and must hold a stamped config (a runtime may pick any entry its own platform matching allows, an arm64
// variant fallback among them), so the proof is of the whole image; with a platform the index must also list it. An
// index with a platform twice (variant included) or an entry with none is refused. Every manifest read must hash to the digest asked for. A content proof is kept for ProxyImageProven. A tag-only reference,
// an unreachable registry, another config and a build with no stamp each return a *ProxyProofError and keep nothing:
// unproven fails closed. The proof is in addition to the engine's own check of what it pulls, not instead of it.
func ProveProxyImage(ctx context.Context, v, image, platform string, fetch ManifestFetch) (ProxyProof, error) {
	if tag, ok := strings.CutPrefix(image, ReleaseProxyRepo+":"); ok && ReleaseVersion.MatchString(tag) {
		return ProxyProof{Release: tag, Rule: ProofRuleTag, Tag: tag}, nil
	}
	if r := ProxyImageRelease(v, ReleaseProxyDigests(), image); r != "" {
		_, digest, _ := strings.Cut(image, "@")
		return ProxyProof{Release: r, Rule: ProofRuleManifestDigest, ManifestDigest: digest}, nil
	}
	configs := ReleaseProxyConfigDigests()
	if !ReleaseVersion.MatchString(v) || len(configs) == 0 {
		return ProxyProof{}, &ProxyProofError{ProofCauseNotStamped, "this build carries no release proxy image digests"}
	}
	repo, digest, pinned := strings.Cut(image, "@")
	if !pinned {
		return ProxyProof{}, &ProxyProofError{ProofCauseTagOnly, "the image is named by tag, which a registry can move: pin the mirror's copy by digest"}
	}
	if !proxyDigestRE.MatchString(digest) {
		return ProxyProof{}, &ProxyProofError{ProofCauseUnreadable, "the image's digest is not a sha256 digest"}
	}
	if fetch == nil {
		return ProxyProof{}, &ProxyProofError{ProofCauseNoReader, "no registry client is configured to read the image's manifest"}
	}
	repo = proxyImageRepo(repo)
	read := func(d string) (ProxyManifest, error) {
		m, err := fetch(ctx, repo, d)
		if unusableManifestRead(err) {
			// The registry answered with something that is not the manifest or not one this check reads, or the client
			// will not contact the target at all: reading it again will not change that. A 404, a 401 and a transport
			// error can, and are read again.
			return m, &ProxyProofError{ProofCauseUnreadable, err.Error()}
		}
		if err != nil {
			return m, &ProxyProofError{ProofCauseUnreachable, err.Error()}
		}
		if m.Digest != d {
			return m, &ProxyProofError{ProofCauseUnreadable, fmt.Sprintf("the registry answered %q for %s", m.Digest, d)}
		}
		return m, nil
	}
	top, err := read(digest)
	if err != nil {
		return ProxyProof{}, err
	}
	held, err := proxyConfigsHeld(top, platform, configs, read)
	if err != nil {
		return ProxyProof{}, err
	}
	p := ProxyProof{Release: v, Rule: ProofRuleConfigDigest, ManifestDigest: digest, ConfigDigest: strings.Join(held, ","), Platform: platform}
	recordProxyProof(image, p)
	return p, nil
}

// proxyConfigsHeld returns the config digests the image top names, each of them in configs. An index must list 1 to
// maxProxyIndexEntries images, none with the same os, architecture and variant. Every one of them is read and must hold
// a stamped config, so the proof covers the whole image, whichever entry a runtime picks. With a platform, the index
// must also list it.
func proxyConfigsHeld(top ProxyManifest, platform string, configs []string, read func(string) (ProxyManifest, error)) ([]string, error) {
	check := func(m ProxyManifest) (string, error) {
		if !slices.Contains(configs, m.Config) {
			return "", &ProxyProofError{ProofCauseNotRelease, fmt.Sprintf("the image's config %s is not one of this release's proxy images", m.Config)}
		}
		return m.Config, nil
	}
	if top.Config != "" {
		if len(top.Children) != 0 {
			return nil, &ProxyProofError{ProofCauseUnreadable, "the manifest names both a config and index entries"}
		}
		c, err := check(top)
		return []string{c}, err
	}
	// Every entry is looked at before any is set aside, so a platform listed twice or an entry with no platform is seen
	// whatever the node is. Only an entry known to be an attestation is not an image a node could pull.
	var runnable []ProxyChild
	for _, c := range top.Children {
		switch {
		case c.Attestation:
		case !c.Image:
			return nil, &ProxyProofError{ProofCauseUnreadable, "the index lists " + c.Digest + ", which is not an image manifest"}
		case c.OS == "" || c.Arch == "":
			return nil, &ProxyProofError{ProofCauseUnreadable, "the index lists " + c.Digest + " with no platform"}
		default:
			runnable = append(runnable, c)
		}
	}
	if n := len(runnable); n == 0 || n > maxProxyIndexEntries || len(top.Children) > 2*maxProxyIndexEntries {
		return nil, &ProxyProofError{ProofCauseUnreadable, fmt.Sprintf("the index lists %d images among %d entries; a copy of the release image lists 1 to %d images", n, len(top.Children), maxProxyIndexEntries)}
	}
	seen := map[string]bool{}
	for _, c := range runnable {
		// The variant is part of the platform: a runtime picks among entries for one architecture by variant.
		if k := c.OS + "/" + c.Arch + "/" + c.Variant; seen[k] {
			return nil, &ProxyProofError{ProofCauseAmbiguous, fmt.Sprintf("the index has more than one entry for %s", k)}
		} else {
			seen[k] = true
		}
	}
	// Whichever entry a runtime's own platform matching picks (an arm64 variant fallback, say) must be the release's, so
	// every runnable entry is read, whatever the node is. A node's platform must be listed too.
	if platform != "" && !slices.ContainsFunc(runnable, func(c ProxyChild) bool { return c.OS+"/"+c.Arch == platform }) {
		return nil, &ProxyProofError{ProofCausePlatform, "the index has no entry for " + platform}
	}
	var held []string
	for _, child := range runnable {
		m, err := read(child.Digest)
		if err != nil {
			return nil, err
		}
		if m.Config == "" {
			return nil, &ProxyProofError{ProofCauseUnreadable, "the index lists " + child.Digest + ", which is not an image manifest"}
		}
		c, err := check(m)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(held, c) {
			held = append(held, c)
		}
	}
	return held, nil
}

// unusableManifestRead is whether err says reading the same manifest again cannot help: a shape this check does not
// accept (a body that is not JSON included), bytes that are not the digest asked for, a body over its bound, or a
// target the registry client refuses to contact (loopback, link-local, not https).
func unusableManifestRead(err error) bool {
	var un *imageadmit.Unavailable
	return errors.Is(err, imageadmit.ErrManifestShape) || errors.Is(err, imageadmit.ErrDigestMismatch) ||
		errors.Is(err, imageadmit.ErrTooLarge) || errors.As(err, &un) && un.Cause == imageadmit.CauseRefused
}

// proxyImageRepo is ref without its tag: the repository a digest is read from.
func proxyImageRepo(ref string) string {
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i:], "/") {
		return ref[:i]
	}
	return ref
}

// ProxyProofWatch is StartProxyProof's input.
type ProxyProofWatch struct {
	Version, Image string
	// Platform is where the image will be pulled ("linux/arm64"), "" when not known (see ProveProxyImage).
	Platform string
	Fetch    ManifestFetch
	// OnProven runs once when a registry read proved the image by its config; a runner sends its caps again.
	OnProven func()
	// Prove judges the image after its manifests are read; nil is ProveProxyImage. A test supplies its own.
	Prove func(ctx context.Context, v, image, platform string, fetch ManifestFetch) (ProxyProof, error)
	// Retry is the first wait between reads of an unreachable registry (default one minute); it doubles to ten.
	Retry time.Duration
}

// StartProxyProof proves w.Image now and says so in the log: the rule that proved it, or the cause that did not. A
// build with no stamp says nothing, and an image the stamp already proves reads nothing. A registry that cannot be reached is read
// again in the background, every Retry doubling, until it answers or ctx ends; a refusal that reading again cannot
// change (another config, a tag) is logged once. Only the first read blocks the caller, for at most 30 seconds.
func StartProxyProof(ctx context.Context, w ProxyProofWatch) {
	if w.Image == "" {
		return
	}
	attempt := proofAttemptFor(ctx, w)
	if !attempt() || ctx.Err() != nil {
		return
	}
	go retryProof(ctx, w.Retry, attempt)
}

// proofAttemptFor is one read-and-judge of w.Image, bounded by proofAttempt; it says whether another read could help.
// A read that ctx cut short says nothing: the image it was for is no longer the one in use, or the process is ending.
func proofAttemptFor(ctx context.Context, w ProxyProofWatch) (attempt func() (retry bool)) {
	return func() (retry bool) {
		actx, cancel := context.WithTimeout(ctx, proofAttempt)
		defer cancel()
		prove := w.Prove
		if prove == nil {
			prove = ProveProxyImage
		}
		p, err := prove(actx, w.Version, w.Image, w.Platform, w.Fetch)
		var pe *ProxyProofError
		switch {
		case ctx.Err() != nil:
			return false
		case err == nil:
			slog.InfoContext(ctx, "the proxy image is proven to be this release's", append([]any{"image", w.Image}, p.Fields()...)...)
			if w.OnProven != nil && p.Rule == ProofRuleConfigDigest {
				w.OnProven()
			}
			return false
		case errors.As(err, &pe) && pe.Cause == ProofCauseNotStamped:
			return false
		case errors.As(err, &pe) && pe.Cause == ProofCauseUnreachable:
			slog.WarnContext(ctx, "the proxy image is not yet proven to be this release's; the registry could not be read, and this tries again",
				"image", w.Image, "cause", pe.Cause, "detail", pe.Detail)
			return true
		default:
			slog.WarnContext(ctx, "the proxy image is not proven to be this release's", "image", w.Image, "cause", causeOf(err), "detail", err.Error())
			return false
		}
	}
}

// retryProof runs attempt again, each wait doubling from first (default a minute) to ten, until it says stop or ctx ends.
func retryProof(ctx context.Context, first time.Duration, attempt func() bool) {
	wait := first
	if wait <= 0 {
		wait = proofRetryFirst
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if !attempt() {
			return
		}
		wait = min(wait*2, proofRetryMax)
	}
}

func causeOf(err error) string {
	var pe *ProxyProofError
	if errors.As(err, &pe) {
		return pe.Cause
	}
	return "unknown"
}
