// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// workspaceProfile decodes a workspace's opaque profile blob into the scanner's
// WorkspaceProfile. Returns ok=false when there is no profile yet (unscanned) or
// it is malformed.
func workspaceProfile(ws types.Workspace) (workspacescan.WorkspaceProfile, bool) {
	if len(ws.Profile) == 0 {
		return workspacescan.WorkspaceProfile{}, false
	}
	var p workspacescan.WorkspaceProfile
	if err := json.Unmarshal(ws.Profile, &p); err != nil {
		return workspacescan.WorkspaceProfile{}, false
	}
	return p, true
}

// byoiCacheKey and repoDevcontainerCacheKey namespace the SAME shared
// ImageRef/BuiltProfileHash cache columns the generated-devcontainer lane
// uses (WorkspaceProfile.CacheKey) so all three build lanes can share one
// per-workspace cache slot without colliding: switching a workspace between
// a byoi base image, a repo's own devcontainer, and the generated toolchain
// image always busts the cache (the hash's own lane prefix differs), rather
// than one lane reading a stale image built by a different lane.

// byoiCacheKey keys the FinalizeBase wrap on (kind, base ref).
func byoiCacheKey(kind, image string) string {
	sum := sha256.Sum256([]byte("byoi|" + kind + "|" + image))
	return hex.EncodeToString(sum[:])
}

// repoDevcontainerCacheKey keys a repo's own devcontainer build on (clone URL,
// ref). Like the generated-devcontainer lane, this
// does not detect the repo's CONTENT changing at a fixed ref (a branch head
// moving) — the same honesty ceiling profile-hash caching already accepts.
func repoDevcontainerCacheKey(url, ref string) string {
	sum := sha256.Sum256([]byte("repo-devcontainer|" + url + "|" + ref))
	return hex.EncodeToString(sum[:])
}

// errWorkspaceRefUnsupported refuses a workspace repository source that names a ref, for the repository's own
// devcontainer. The image builder builds the default branch whatever ref is asked, so an image cached under that ref
// was built from the default branch too: the refusal comes before the cache, and the run fails rather than run on the
// convention image.
var errWorkspaceRefUnsupported = errors.New("a devcontainer build can't use a branch, tag or commit yet: the image builder always builds the repository's default branch. Remove the ref from the workspace's repository source to build its default branch")

// repoDevcontainerImageCaveats fires when the session's image comes from the
// repo's OWN devcontainer (resolveWorkspaceImage's repo-own-devcontainer
// lane, source="repo-devcontainer"), which is built AS-IS from the repo's
// devcontainer file — it never bakes claude-code
// (resolveWorkspaceImage's own doc comment: "deliberate, not an oversight").
// The Record pane tells the operator to drive the agent in this sandbox and
// wires model credentials for it regardless, so a silent absence reads as a
// broken session rather than an image that legitimately doesn't carry the
// CLI. Uses the SAME predicate resolveWorkspaceImage's repo-devcontainer
// branch gates on (repoOwnDevcontainerURL). fellBack is the resolve result:
// the run got the convention image because no builder is configured or the
// build failed, so the caveat says that instead.
func repoDevcontainerImageCaveats(ws types.Workspace, fellBack bool) []string {
	// An explicit BaseImage choice takes precedence over this lane in
	// resolveWorkspaceImage (checked first) — mirror that here so the caveat
	// never fires for a session that will actually run the operator's chosen
	// base image instead.
	if b := ws.BaseImage; b != nil && b.Kind != "recommended" && strings.TrimSpace(b.Image) != "" {
		return nil
	}
	p, ok := workspaceProfile(ws)
	if !ok || repoOwnDevcontainerURL(ws, p) == "" {
		return nil
	}
	if fellBack {
		return []string{
			"This workspace's repo has its own devcontainer, but it was not built (no image builder is configured, " +
				"or the build failed), so this session runs Wardyn's convention agent image without the repo's toolchain.",
		}
	}
	return []string{
		"This workspace's image is built from the repo's OWN devcontainer, not Wardyn's generated one — " +
			"claude-code is present only if the repo's devcontainer installs it itself.",
	}
}

// cachedImageStillPresent guards every cache-hit branch below: a cached image_ref the daemon no longer has (pruned, host replaced, a
// different daemon this control plane now talks to) would otherwise be a PERMANENT dead end: every launch would "hit" the cache,
// dispatch the missing ref, and fail at "no such image" with no automatic recovery short of clearing the row by hand. When the wired
// Runner can answer (runner.ImageChecker, the docker substrate), consult it and treat "not present" as a cache MISS so
// resolveWorkspaceImage falls through to a rebuild. A Runner that cannot answer (unwired, or a substrate with no local cache notion)
// is "unknown": fail-open, matching resolveWorkspaceImage's posture everywhere else. A run launch holds ref first
// (runner.HoldImage), so a refresh cannot reclaim it between this check and the sandbox's creation.
func (s *Server) cachedImageStillPresent(ctx context.Context, ref string) bool {
	runner.HoldImage(ctx, ref)
	ic, ok := s.cfg.Runner.(runner.ImageChecker)
	if !ok {
		return true
	}
	present, err := ic.ImagePresent(ctx, ref)
	if err != nil {
		return true
	}
	return present
}

// removeStaleImage best-effort reclaims a workspace-built image tag a caller is about to supersede: every resolveWorkspaceImage
// build lane mints a fresh, uniquely-named local tag on every cache miss, and a rescan, an image-choice edit or a workspace delete
// would each leak a full docker image forever. No-op when ref is empty (nothing built yet), ref == next (the cache actually hit), or
// the wired Runner doesn't implement the optional runner.ImageRemover capability (the daemon's Orchestrator does, and removes
// nothing when no local substrate keeps images). A ref a run launch holds is kept: the launch selected it and has not created its
// sandbox yet. Errors are logged, never surfaced: the NEW image already built or is in use; failing to reclaim the old one is a
// disk-usage regret, not a launch blocker.
func (s *Server) removeStaleImage(ctx context.Context, ref, next string) {
	if ref == "" || ref == next {
		return
	}
	ir, ok := s.cfg.Runner.(runner.ImageRemover)
	if !ok {
		return
	}
	held, err := runner.RemoveUnlessHeld(ctx, ref, ir.ImageRemove)
	if held {
		slog.InfoContext(ctx, "wardynd: kept a superseded workspace image a run launch is using", slog.String("image", ref))
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not reclaim superseded workspace image",
			slog.String("image", ref), slog.Any("err", err))
	}
}

// runImageReclaimBound bounds reclaimRunImageAfterTeardown's reads, well inside backgroundShutdownBudget. The removal is
// not under it: runner.RemoveUnlessHeld bounds itself once it holds the image lock, so a reclaim queued behind others is
// not spent while it waits.
const runImageReclaimBound = 30 * time.Second

// perRunImageTag reports whether ref has the form of a tag Wardyn built in run runID's launch: a custom image wrapped
// for it or its dev container image. A workspace's chosen base image is wrapped under the same form and then kept on
// the workspace row for later runs, so the form alone does not make a tag removable (reclaimRunImageAfterTeardown).
func perRunImageTag(runID uuid.UUID, ref string) bool {
	id := runID.String()
	return ref == "wardyn-byoi/"+id+":latest" || ref == "wardyn-devcontainer/"+id+":latest"
}

// reclaimRunImageAfterTeardown removes, in the background, the image tag Wardyn built for this run alone, once a
// confirmed teardown has cleared the run's sandbox ref: with no sandbox the run cannot be revived, so nothing reads
// that tag again unless a workspace row records it. It re-reads the run and removes nothing unless the run is terminal, has no sandbox ref and runs its
// own per-run tag. A launch holding the tag keeps it (runner.RemoveUnlessHeld). Errors are logged only, as
// removeStaleImage's are: a tag left behind costs disk, never a run.
func (s *Server) reclaimRunImageAfterTeardown(ctx context.Context, runID uuid.UUID) {
	ir, ok := s.cfg.Runner.(runner.ImageRemover)
	if !ok || s.cfg.Store == nil {
		return
	}
	base := context.WithoutCancel(ctx)
	s.goBackground(func() {
		ctx, cancel := context.WithTimeout(base, runImageReclaimBound)
		defer cancel()
		run, err := s.cfg.Store.GetRun(ctx, runID)
		if err != nil || !isTerminalRunState(run.State) || run.SandboxRef != "" || !perRunImageTag(runID, run.Image) {
			return
		}
		// A workspace's chosen base image is wrapped under the tag of the run that first built it and kept on the workspace
		// row for every later run (resolveWorkspaceImage). That tag is the workspace's: removeStaleImage reclaims it when it is
		// superseded. A list that cannot be read removes nothing.
		wss, err := s.cfg.Store.ListWorkspaces(ctx)
		if err != nil || slices.ContainsFunc(wss, func(ws types.Workspace) bool { return ws.ImageRef == run.Image }) {
			return
		}
		held, err := runner.RemoveUnlessHeld(base, run.Image, ir.ImageRemove)
		switch {
		case held:
			slog.InfoContext(ctx, "wardynd: kept an ended run's own image a run launch is using",
				slog.String("run_id", runID.String()), slog.String("image", run.Image))
		case err != nil:
			slog.WarnContext(ctx, "wardynd: could not remove an ended run's own image",
				slog.String("run_id", runID.String()), slog.String("image", run.Image), slog.Any("err", err))
		}
	})
}

// orNop is f, or a no-op when f is nil.
func orNop(f func()) func() {
	if f == nil {
		return func() {}
	}
	return f
}

// resolveWorkspaceImage returns the sandbox image for a run driven by its PRIMARY onboarded workspace, or ok=false to fall through
// to the convention image. Order (all fail-OPEN: any failure returns ok=false, never blocks the run):
//   - an explicit BaseImage CHOICE ("registry"/"byo"/"custom") → use it;
//   - a REPO PRIMARY source (Sources[0]) whose profile HasDevcontainer → build the repo's own devcontainer;
//   - a cached generated image still valid for the current profile hash → reuse;
//   - else generate a devcontainer for the detected toolchain, build and cache it.
//
// logSink, when non-nil, receives the build's output live (the wizard Build step); nil falls back to the ImageBuilder's own default.
// It audits its own build success/failure against runID. announceBuild, when non-nil, is called immediately before each of the three
// builder calls and never on a cache hit, so a run's status line says "building" only while a build is running; nil for a caller
// whose id is not a run (the workspace Build step passes a build id).
func (s *Server) resolveWorkspaceImage(ctx context.Context, runID uuid.UUID, primary types.Workspace, logSink io.Writer, announceBuild func()) (string, bool) {
	res := s.resolveWorkspaceImageWith(ctx, runID, primary, logSink, announceBuild, imageResolveOpts{})
	return res.Image, res.OK
}

// errSavedImageWontWrap is a failed launch's cause when the builder would not wrap a workspace's saved base image: the
// builder's own text names the reference, which stays in the log.
var errSavedImageWontWrap = errors.New("the workspace's saved base image would not wrap; the builder's answer is in the server log")

// imageResolveOpts are what the workspace Build door asks of resolveWorkspaceImageWith beyond a
// run launch's resolve.
type imageResolveOpts struct {
	// Refresh rebuilds from fresh inputs whatever the row caches (reason `refresh`): no cache hit
	// is taken, the generated lane resolves its inputs anew, and a wrapped base is pulled again.
	Refresh bool
	// ObservedRef is the image_ref the requester saw; a Refresh swaps against it, not against a
	// ref read after the build.
	ObservedRef string
	// ReclaimLoser removes a build's own tag when its swap is lost, and reports the loss as not
	// OK. The build door sets it; a run launch keeps its image, which its run is about to start.
	ReclaimLoser bool
	// Pinned is the ref image admission pinned the run's member image to (imagePin): a chosen base image is
	// run as it, or wrapped FROM it, and a stored wrap serves the run only when built FROM its digest.
	Pinned string
	// WithholdBase says the run's member is not served the workspace's saved base image reference (an operator-owned
	// workspace's), so the run.build rows and the returned refusal name the saved image, not the reference. The cause
	// stays in the server log.
	WithholdBase bool
}

// observedRef is the ref the swap compares against: what the requester saw (a refresh) or
// the row snapshot.
func (o imageResolveOpts) observedRef(primary types.Workspace) string {
	if o.Refresh {
		return o.ObservedRef
	}
	return primary.ImageRef
}

// reason is why the build runs: a refresh says so, else the cache's own answer.
func (o imageResolveOpts) reason(primary types.Workspace, key string) string {
	if o.Refresh {
		return types.ImageBuildReasonRefresh
	}
	return imageBuildReason(primary, key)
}

// imageResolveResult is resolveWorkspaceImageWith's answer. Superseded is a lost swap: the image
// built, but another build owns image_ref. With ReclaimLoser the loser's tag is gone and OK is false.
type imageResolveResult struct {
	Image          string
	OK, Superseded bool
	Record         *types.ImageBuild
	// BaseErr is a refusal the caller must not replace with the convention image: the workspace's chosen base image failed to wrap, or its repository source names a ref the image builder cannot build. Set on those failures only, so a caller can tell them from the lanes that may fall back.
	BaseErr error
	// ImageArches are a ready prewrapped base image's checked architectures; nil for any other image.
	ImageArches []string
}

// prewrappedWorkspaceImage resolves a workspace's prewrapped base image: checked at registration and run as
// is, with no wrap, no cache and no build record. Only a ready row resolves; anything else returns BaseErr,
// and the caller decides what that does to the run.
func (s *Server) prewrappedWorkspaceImage(ctx context.Context, ref string) imageResolveResult {
	pw, refusal := s.prewrappedRunImage(ctx, ref)
	switch {
	case refusal != nil && refusal.err != nil:
		// The store's text stays in the log: BaseErr reaches the member's failure hint.
		slog.ErrorContext(ctx, "wardynd: a workspace's prewrapped base image could not be read", slog.String("ref", ref), slog.Any("err", refusal.err))
		return imageResolveResult{BaseErr: errors.New("the prewrapped base image could not be read")}
	case refusal != nil && refusal.body.Reason == reasonPrewrappedImageNotRegistered:
		// Not the refusal's own sentence: it names the reference, which the member who launched the workspace is not served.
		return imageResolveResult{BaseErr: errors.New(prewrappedNotReadyMsg(workspaceSavedImage))}
	case refusal != nil:
		return imageResolveResult{BaseErr: errors.New(refusal.body.Error)}
	case pw == nil:
		return imageResolveResult{BaseErr: errPrewrappedNotRegistered}
	}
	return imageResolveResult{Image: pw.Image, OK: true, ImageArches: pw.Check.AcceptedArches}
}

// byoiWrapCached reports whether primary's cached image is the wrap of the same base ref (byoiHash), still
// present, and built from opts' pin, so a launch reuses it instead of wrapping again.
func (s *Server) byoiWrapCached(ctx context.Context, primary types.Workspace, byoiHash string, opts imageResolveOpts) bool {
	return !opts.Refresh && primary.ImageRef != "" && primary.BuiltProfileHash == byoiHash && s.cachedImageStillPresent(ctx, primary.ImageRef) &&
		s.wrapBuiltFromPin(ctx, primary, opts.Pinned)
}

// resolveWorkspaceImageWith is resolveWorkspaceImage with opts, and the full answer.
func (s *Server) resolveWorkspaceImageWith(ctx context.Context, runID uuid.UUID, primary types.Workspace, logSink io.Writer,
	announceBuild func(), opts imageResolveOpts) imageResolveResult {
	announce := orNop(announceBuild)
	fail := imageResolveResult{}
	reasonFor := func(key string) string { return opts.reason(primary, key) }
	buildAudit := func(outcome string, extra map[string]any) {
		// Bounded, and not on ctx: a build's row is written even when a kill of its run, or the
		// build's deadline, has ended the context the build ran on.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
		defer cancel()
		extra["workspace_id"] = primary.ID.String()
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.build",
			runID.String(), outcome, mustJSON(extra)))
	}
	commit := func(rec *types.ImageBuild, extra map[string]any) imageResolveResult {
		return s.commitImage(ctx, primary, opts, rec, extra, buildAudit)
	}

	// An explicit base-image CHOICE takes precedence over everything below.
	// "recommended" (Wardyn's own convention image for the detected stack) —
	// like a nil BaseImage — falls through to the devcontainer/generated path
	// instead of a fixed ref.
	if prewrappedBase(primary.BaseImage) {
		res := s.prewrappedWorkspaceImage(ctx, primary.BaseImage.Image)
		if res.OK && opts.Pinned != "" {
			res.Image = opts.Pinned
		}
		return res
	}
	if b := primary.BaseImage; b != nil && b.Kind != "recommended" && strings.TrimSpace(b.Image) != "" {
		// What a failed launch's run.build rows name as the base: the reference, or the saved image when the member is not served it.
		shownBase := b.Image
		if opts.WithholdBase {
			shownBase = workspaceSavedImage
		}
		if s.cfg.ImageBuilder == nil {
			// The workspace_id door hard-400s a base_image with no builder
			// wired (imageBuildRefusal, run after the seed); the UI door has
			// no such gate, so at minimum AUDIT that the operator's chosen base image
			// was DROPPED for the convention image rather than swapping it silently.
			// (Fully closing the door = the UI sending workspace_id — later UI batch.)
			// "failure" with skipped: the outcome CHECK refuses "skipped", and the row was lost.
			// 0.10.x switches this to a skipped outcome. fail_closed:false keeps it from reading
			// as why a run failed (audit.ts FAILED cause).
			buildAudit("failure", map[string]any{
				"source": "base_image:" + b.Kind, "base": shownBase, "skipped": true, "fail_closed": false,
				"reason": "no image builder wired; base image dropped for the convention image",
			})
			return fail
		}
		// A digest registered as a prewrapped image runs that row, or fails while it is not ready, as the run
		// request's own image does: a wrap, or a cached one, would run the digest around its check.
		pw, refusal := s.prewrappedRunImage(ctx, b.Image)
		if refusal != nil {
			msg := refusal.body.Error
			switch {
			case refusal.err != nil:
				slog.ErrorContext(ctx, "wardynd: a workspace's base image could not be read as a prewrapped image",
					slog.String("ref", b.Image), slog.Any("err", refusal.err))
				msg = "the prewrapped base image could not be read"
			case opts.WithholdBase && refusal.body.Reason == reasonPrewrappedImageNotRegistered:
				msg = prewrappedNotReadyMsg(workspaceSavedImage)
			}
			buildAudit("failure", map[string]any{"source": "base_image:" + b.Kind, "base": shownBase, "error": msg})
			return imageResolveResult{BaseErr: errors.New(msg)}
		}
		if pw != nil {
			return imageResolveResult{Image: cmp.Or(opts.Pinned, pw.Image), OK: true, ImageArches: pw.Check.AcceptedArches}
		}
		// Cache the wrap PER (workspace, base ref): without it, a record/replay
		// session would re-wrap the SAME base image on every single session
		// launch (a tag embedding runID guarantees a cache miss even when
		// nothing about the base image changed), turning every record/verify
		// click into a multi-minute rebuild. byoiCacheKey
		// namespaces the shared ImageRef/BuiltProfileHash cache columns so a
		// workspace switching FROM a byoi/repo-devcontainer/generated lane (or
		// to a different base ref) always busts the cache instead of reading a
		// stale image built for a different source.
		byoiHash := byoiCacheKey(b.Kind, b.Image)
		if s.byoiWrapCached(ctx, primary, byoiHash, opts) {
			hit := map[string]any{"source": "base_image:" + b.Kind, "base": b.Image, "image": primary.ImageRef, "cache_hit": true}
			s.addCacheHitFields(ctx, primary, hit)
			buildAudit("success", hit)
			return imageResolveResult{Image: primary.ImageRef, OK: true}
		}
		// Wrap the operator's base image the SAME way the workspace_id door does:
		// FinalizeBase copies the runner tools + agent-run in and tags it
		// wardyn-byoi/<runid>, which ALSO arms dispatch's fail-closed harness selftest
		// (runs_dispatch.go keys it off the wardyn-byoi/ prefix). Skipping this would
		// let a UI-door run launch the raw image with no agent-run, failing with an
		// opaque exec error, while the CLI path stays wrapped + selftest-gated.
		// "custom" Steps are not layered here (no builder method layers Dockerfile
		// lines on a base yet) — same as the req.Image path's own verbatim wrap.
		outTag := "wardyn-byoi/" + runID.String() + ":latest"
		reason := reasonFor(byoiHash)
		announce()
		built, berr := s.cfg.ImageBuilder.FinalizeBase(ctx, cmp.Or(opts.Pinned, b.Image), outTag, logSink, opts.Refresh)
		if berr != nil {
			if opts.WithholdBase {
				// The builder's text names the reference: the log keeps it, the row and the hint do not.
				buildAudit("failure", map[string]any{"source": "base_image:" + b.Kind, "base": shownBase,
					"error": auditStep(ctx, auditStepBuildRunImage, berr, slog.String("run_id", runID.String()))})
				return imageResolveResult{BaseErr: errSavedImageWontWrap}
			}
			buildAudit("failure", map[string]any{"source": "base_image:" + b.Kind, "base": b.Image, "error": berr.Error()})
			return imageResolveResult{BaseErr: berr}
		}
		in := types.ImageBuildInputs{Base: types.ImageBuildRef{Ref: b.Image, Digest: built.BaseDigest}}
		rec := newImageBuild(types.ImageBuildLaneBYOI, byoiHash, runID, reason, in, built, s.cfg.Now())
		return commit(rec, map[string]any{"source": "base_image:" + b.Kind, "base": b.Image})
	}

	if s.cfg.ImageBuilder == nil {
		return fail
	}

	p, ok := workspaceProfile(primary)
	if !ok {
		return fail // unscanned/malformed → convention image
	}

	// A repo PRIMARY source (Sources[0]) carrying its OWN devcontainer: respect
	// it, build from the repo — UNLESS the source is an SSH URL. The image
	// builder (envbuilder) clones with no minted key / known_hosts / :443
	// ProxyCommand — only the agent-run sandbox has that wiring — so an SSH
	// devcontainer build would fail auth; fall through to a generated toolchain
	// image, and agent-run still clones the repo with the run's ssh_key grant.
	//
	// This lane builds the repo's own devcontainer verbatim and never bakes the
	// standard agent-tool install (gen.go's package comment says why the
	// non-rewriting alternatives were rejected), so claude-code is absent from this
	// image unless the operator's devcontainer installs it — deliberate.
	if url := repoOwnDevcontainerURL(primary, p); url != "" {
		repoSrc := primary.Sources[0]
		if repoSrc.Ref != "" {
			// SECURITY: before the cache too, since an image cached under this ref was built from the default branch.
			// BaseErr, so the launch fails the run instead of substituting the convention image.
			buildAudit("failure", map[string]any{"source": "repo-devcontainer", "ref": repoSrc.Ref, "error": errWorkspaceRefUnsupported.Error()})
			return imageResolveResult{BaseErr: errWorkspaceRefUnsupported}
		}
		// Cache per (repo URL, ref), the same fix as the byoi branch above:
		// without it, this lane would rebuild the repo's OWN devcontainer on
		// every session (a fixed tag, but no cache-hit check before building
		// it), even though nothing about the repo ref had changed between sessions.
		repoHash := repoDevcontainerCacheKey(url, repoSrc.Ref)
		if !opts.Refresh && primary.ImageRef != "" && primary.BuiltProfileHash == repoHash && s.cachedImageStillPresent(ctx, primary.ImageRef) {
			hit := map[string]any{"source": "repo-devcontainer", "image": primary.ImageRef, "cache_hit": true}
			s.addCacheHitFields(ctx, primary, hit)
			buildAudit("success", hit)
			return imageResolveResult{Image: primary.ImageRef, OK: true}
		}
		tag := "wardyn-workspace/" + primary.ID.String() + ":devcontainer-" + runID.String()[:8]
		reason := reasonFor(repoHash)
		announce()
		built, err := s.cfg.ImageBuilder.BuildDevcontainer(ctx, url, repoSrc.Ref, tag, logSink)
		if err != nil {
			buildAudit("failure", map[string]any{"source": "repo-devcontainer", "error": err.Error()})
			return fail
		}
		in := types.ImageBuildInputs{Repo: &types.ImageBuildRepo{URL: repoRecordURL(url), Ref: repoSrc.Ref}}
		rec := newImageBuild(types.ImageBuildLaneRepo, repoHash, runID, reason, in, built, s.cfg.Now())
		return commit(rec, map[string]any{"source": "repo-devcontainer"})
	}
	if len(primary.Sources) > 0 && primary.Sources[0].Type == types.WorkspaceSourceTypeRepo && p.HasDevcontainer {
		if _, ssh := sshCloneHost(primary.Sources[0].Source); ssh {
			// "failure" with skipped, as above. 0.10.x switches this to a skipped outcome.
			// fail_closed:false keeps it from reading as why a run failed (audit.ts FAILED cause).
			buildAudit("failure", map[string]any{"source": "repo-devcontainer", "skipped": true, "fail_closed": false,
				"reason": "ssh-source-not-buildable-by-image-builder"})
		}
	}

	hash := p.CacheKey()
	// Reuse a cached generated image when the profile is unchanged.
	if !opts.Refresh && primary.ImageRef != "" && primary.BuiltProfileHash == hash && s.cachedImageStillPresent(ctx, primary.ImageRef) {
		hit := map[string]any{"source": "generated-devcontainer", "image": primary.ImageRef, "cache_hit": true}
		s.addCacheHitFields(ctx, primary, hit)
		buildAudit("success", hit)
		return imageResolveResult{Image: primary.ImageRef, OK: true}
	}

	return s.buildGeneratedImage(ctx, runID, primary, p, hash, reasonFor(hash), logSink, announce, buildAudit, commit)
}

// buildGeneratedImage builds the generated devcontainer for p and records it. A fresh build
// (nothing built, or a different key) resolves the base and features and pins what resolves.
// When the key matches but the host lost the image and the record is current, it rebuilds from
// the record's pins and resolves nothing (ruling Q4): an input the registry no longer has fails
// the build naming it, and an input the record left unpinned floats and stays unpinned.
func (s *Server) buildGeneratedImage(ctx context.Context, runID uuid.UUID, primary types.Workspace, p workspacescan.WorkspaceProfile,
	hash, reason string, logSink io.Writer, announce func(), buildAudit func(string, map[string]any),
	commit func(*types.ImageBuild, map[string]any) imageResolveResult) imageResolveResult {
	fail := func(extra map[string]any) imageResolveResult {
		extra["source"] = "generated-devcontainer"
		buildAudit("failure", extra)
		return imageResolveResult{}
	}
	in, err := workspacescan.GeneratedInputs(p, workspacescan.Pins{})
	if err != nil {
		return fail(map[string]any{"error": err.Error()})
	}
	var pins workspacescan.Pins
	rebuild := false
	if reason == types.ImageBuildReasonImageMissing {
		// The image is already known gone; asking the builder again could only fail and lose the pins.
		if rec := currentImageBuild(primary); rec != nil && rec.Lane == types.ImageBuildLaneGenerated {
			rebuild, pins = true, workspacescan.PinsFromInputs(rec.Inputs)
		}
	}
	if rebuild {
		if gone := s.pinnedInputsGone(ctx, in, pins); len(gone) > 0 {
			return fail(map[string]any{"error": pinnedInputGoneError, "difference": gone})
		}
	} else {
		pins = s.resolveGeneratedPins(ctx, in)
	}
	files, err := workspacescan.GenerateDevcontainer(p, pins)
	if err != nil {
		return fail(map[string]any{"error": err.Error()})
	}
	if in, err = workspacescan.GeneratedInputs(p, pins); err != nil {
		return fail(map[string]any{"error": err.Error()})
	}
	tag := "wardyn-workspace/" + primary.ID.String() + ":" + hash[:12] + "-" + runID.String()[:8]
	announce()
	built, berr := s.cfg.ImageBuilder.BuildFromDevcontainerFiles(ctx, files, tag, logSink)
	if berr != nil {
		return fail(map[string]any{"error": berr.Error()})
	}
	if !rebuild {
		in = withObservedInstaller(in, built.PinFile)
	}
	rec := newImageBuild(types.ImageBuildLaneGenerated, hash, runID, reason, in, built, s.cfg.Now())
	return commit(rec, map[string]any{"source": "generated-devcontainer"})
}

// refreshNotRecordedMsg is a refresh's failure when its image built but the workspace could not be pointed at it.
const refreshNotRecordedMsg = "Could not record the refreshed image"

// commitImage swaps the built image in and audits the build a success. A refresh whose swap write
// failed is a failure, and keeps its tag: the write may have landed with only its reply lost, and
// the workspace would then name an image removed here.
func (s *Server) commitImage(ctx context.Context, primary types.Workspace, opts imageResolveOpts, rec *types.ImageBuild,
	extra map[string]any, buildAudit func(string, map[string]any)) imageResolveResult {
	superseded, werr := s.commitBuiltImage(ctx, primary, opts.observedRef(primary), rec, extra, opts.ReclaimLoser)
	if werr != nil && opts.Refresh {
		// The wizard reads this back (buildFailureDetail); commitBuiltImage already logged the cause beside cache_warn.
		extra["error"] = refreshNotRecordedMsg
		buildAudit("failure", extra)
		return imageResolveResult{}
	}
	buildAudit("success", extra)
	if superseded && opts.ReclaimLoser {
		return imageResolveResult{Superseded: true, Record: rec}
	}
	return imageResolveResult{Image: rec.Image.Ref, OK: true, Superseded: superseded, Record: rec}
}

// commitBuiltImage caches the built image and its record on the workspace for
// reuse by later runs — a SCOPED compare-and-swap write on the ref this build
// observed (the previous full-row UpdateWorkspace replayed a stale pre-launch
// snapshot over every concurrently-persisted async column). The old tag is
// reclaimed only after an applied swap. A write error or a lost swap is
// non-fatal: the image built and is usable now, so the cause rides the audit row
// as cache_warn. extra gains the build's identity (addBuildRecordFields).
//
// It reports a lost swap and a write error. reclaimLoser removes the loser's own tag on a lost
// swap — and only that tag, since the winner may own the old one; a run launch keeps it, its
// run is about to start it.
func (s *Server) commitBuiltImage(ctx context.Context, primary types.Workspace, observed string, rec *types.ImageBuild, extra map[string]any, reclaimLoser bool) (superseded bool, err error) {
	runner.HoldImage(ctx, rec.Image.Ref) // a launch's new image is held before the swap lets a refresh supersede it
	addBuildRecordFields(extra, rec)
	if s.cfg.Store == nil {
		s.removeStaleImage(ctx, observed, rec.Image.Ref)
		return false, nil
	}
	applied, err := s.cfg.Store.SetWorkspaceBuiltImage(ctx, primary.ID, observed, rec.Image.Ref, rec.CacheKey, rec)
	switch {
	case err != nil:
		extra["cache_warn"] = auditStep(ctx, auditStepRecordImage, err, slog.String("workspace_id", primary.ID.String()))
		return false, err
	case !applied:
		extra["cache_warn"] = "superseded"
		if reclaimLoser {
			s.removeStaleImage(ctx, rec.Image.Ref, "")
		}
		return true, nil
	default:
		s.removeStaleImage(ctx, observed, rec.Image.Ref)
	}
	return false, nil
}

// repoOwnDevcontainerURL returns the clone URL resolveWorkspaceImage builds
// FROM when ws's primary source is a repo carrying its own devcontainer
// (HasDevcontainer) — or "" when that lane does not apply: no repo primary,
// no devcontainer, an SSH source (the image builder cannot clone one — see
// resolveWorkspaceImage's comment), or an unparseable source.
func repoOwnDevcontainerURL(ws types.Workspace, p workspacescan.WorkspaceProfile) string {
	if len(ws.Sources) == 0 || ws.Sources[0].Type != types.WorkspaceSourceTypeRepo || !p.HasDevcontainer {
		return ""
	}
	repoSrc := ws.Sources[0]
	if _, ssh := sshCloneHost(repoSrc.Source); ssh {
		return ""
	}
	return repoCloneURL(repoSrc.Source)
}

// workspaceRunImage is the image a verify/record run executes in: the
// workspace's BUILT devcontainer image (built now if needed), falling back to
// the convention agent image when no builder is configured. Its error is a run
// that could not be read before the build (errRunUnreadBeforeBuild): the caller
// aborts the launch, so the run is failed rather than dispatched on a
// substituted image. arches are a prewrapped image's checked architectures,
// nil for any other image.
func (s *Server) workspaceRunImage(ctx context.Context, runID uuid.UUID, ws types.Workspace) (image string, arches []string, err error) {
	// Bound the build the same way the other three
	// doors do (runs_create.go) — the record/verify launch callers detach
	// from request cancellation before reaching here (context.WithoutCancel),
	// so without its OWN deadline this build could run indefinitely, holding
	// the workspace's serial import-step claim well past the reaper's grace
	// (undispatchedGrace = 2*imageBuildTimeout).
	// A kill of the run stops the build too (trackRunBuild); a run already terminal builds nothing.
	buildCtx, endBuild, live, err := s.trackRunBuild(ctx, runID)
	defer endBuild()
	if err != nil {
		return "", nil, err
	}
	if !live {
		return agentImage("claude-code", s.cfg.AgentImages), nil, nil
	}
	if res := s.resolveWorkspaceImageWith(buildCtx, runID, ws, nil, s.announceImageBuild(ctx, runID), imageResolveOpts{}); res.OK {
		return res.Image, res.ImageArches, nil
	}
	return agentImage("claude-code", s.cfg.AgentImages), nil, nil
}
