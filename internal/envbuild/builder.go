// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

// Package envbuild converts a devcontainer.json repository into a runnable workspace image by
// driving the coder/envbuilder container as a Docker container, keeping envbuilder out of the main
// module's dependency tree. A build has two stages: envbuilder clones the repo and builds the
// devcontainer image in an untrusted-code sandbox, delivering it by pushing to the configured OCI
// registry (fails closed with no registry). Finalize then layers Wardyn's runner tools onto that
// image via a host-daemon FROM+COPY build; FinalizeBase exposes that stage alone as the
// Bring-Your-Own-Image path. Finalize runs outside every confinement tier, so it is wrap-only: bases
// with Docker ONBUILD triggers are refused by preflight (assertWrapSafeBase). See docs/ENVBUILD.md.
package envbuild

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/dockerutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// defaultEnvbuilderImage is the upstream envbuilder release image, pinned by tag AND digest so the
	// default cannot drift; override via Builder.EnvbuilderImage for air-gapped or newer-pin setups.
	defaultEnvbuilderImage = "ghcr.io/coder/envbuilder:1.3.0@sha256:b34ade2fb90a8536df76e7a15c6dd8c6352d0ae835a187b13467fa0c8a71e280"

	// defaultBuildTimeout caps runaway builds so a stuck git-clone or package download doesn't hold a container slot indefinitely.
	defaultBuildTimeout = 30 * time.Minute

	// defaultBuildNetwork is the network mode when none is configured; "none" denies untrusted build code any reachability.
	defaultBuildNetwork = "none"

	// Default resource caps for the build container; bound the blast radius of untrusted build code and are always applied.
	defaultBuildMemoryBytes = int64(4) << 30        // 4 GiB
	defaultBuildNanoCPUs    = int64(2) * 1000000000 // 2.0 CPUs (1e9 == 1 CPU)
	defaultBuildPidsLimit   = int64(2048)

	// maxBuildInputLen bounds caller-supplied string inputs (URL/ref/path/tag) to defeat argument-smuggling specs before they reach envbuilder/git.
	maxBuildInputLen = 2048
)

// Environment variables that tune the build sandbox; Builder fields take precedence when set.
const (
	envBuildNetwork  = "WARDYN_ENVBUILD_BUILD_NETWORK"
	envBuildMemoryMB = "WARDYN_ENVBUILD_BUILD_MEMORY_MB"
	envBuildCPUs     = "WARDYN_ENVBUILD_BUILD_CPUS"
	envMaxContextMB  = "WARDYN_ENVBUILD_MAX_CONTEXT_MB"

	// envToolsDir points at the host directory holding the runner tool binaries the finalize stage layers onto the built image (see Builder.ToolsDir).
	envToolsDir = "WARDYN_ENVBUILD_TOOLS_DIR"

	// envPushedRef overrides the repository ADDRESS the finalize stage pulls the pushed base from,
	// when the host daemon reaches the registry differently than the build container (see
	// docs/ENVBUILD.md); it names an address only — the pushed digest is always appended on top.
	envPushedRef = "WARDYN_ENVBUILD_PUSHED_REF"

	// envRegistryInsecure opts envbuilder's registry traffic out of TLS verification
	// (ENVBUILDER_INSECURE), a blanket toggle not scoped to one host; off by default.
	envRegistryInsecure = "WARDYN_ENVBUILD_REGISTRY_INSECURE"
)

// requiredTools are the Wardyn runner tools that must be present in a built/wrapped image for the runner
// to exec, record, verify, and broker git into it; every gate in this package consumes this list (the shell
// sites agent-run --selftest/ci-run.sh keep their own hardcoded checks). The canonical list is
// types.ImageContractTools, which a prewrapped image's registration check reads too.
var requiredTools = types.ImageContractTools

// Builder drives coder/envbuilder as a container to turn a devcontainer.json repository into a local workspace image.
type Builder struct {
	// cli is the Docker API client; set by New / newWithClient.
	cli        envbuilderDockerAPI
	liveBuilds liveBuildTracker // in-flight build container IDs; see reaper.go
	// reuseIDs maps a reuse key to the ID of the image this process built for it (reuse.go).
	reuseIDs sync.Map
	// baseUses is the pushed bases' local references in use or being removed (holdPushedBase).
	baseMu   sync.Mutex
	baseUses map[string]*baseUse

	// EnvbuilderImage is the envbuilder OCI image reference to use. Defaults to defaultEnvbuilderImage.
	EnvbuilderImage string

	// CacheRepo is the registry repo envbuilder pushes to; the only delivery path (no Docker socket mounted). Empty fails closed.
	CacheRepo string

	// ToolsDir is the host dir holding Wardyn's runner tools (requiredTools); finalize COPYs them onto
	// the image PATH. Empty => WARDYN_ENVBUILD_TOOLS_DIR.
	ToolsDir string

	// DefaultLogSink receives build output when a call passes no per-call sink.
	DefaultLogSink io.Writer

	// BuildTimeout caps total build time. Zero uses defaultBuildTimeout.
	BuildTimeout time.Duration

	// --- Build-sandbox hardening: these knobs bound the blast radius of untrusted repo-controlled build code and default to secure values. ---

	// RegistryHTTP deletes each build's per-build tag from the cache registry once the build is
	// done (deletePushedTag). Nil skips the delete: only New sets it, so a Builder made by a test
	// seam never dials a registry.
	RegistryHTTP *http.Client

	// BuildNetwork is the network mode for the build container. Empty => defaultBuildNetwork ("none")
	// or WARDYN_ENVBUILD_BUILD_NETWORK; opting in also gives the untrusted RUN steps that same network access.
	BuildNetwork string
}

// BuildSpec describes one workspace image build.
type BuildSpec struct {
	// RepoURL is the git URL envbuilder will clone (ENVBUILDER_GIT_URL).
	RepoURL string
	// Ref is a git branch, tag or SHA. Any non-empty Ref is refused (ErrRefUnsupported): the pinned envbuilder cannot check one out.
	Ref string
	// DevcontainerPath is the path inside the repo to devcontainer.json. Any non-empty path is refused (ErrDevcontainerPathUnsupported): the pinned envbuilder ignores it.
	DevcontainerPath string
	// OutputImageTag is the local Docker image reference the finalize stage tags; Build returns this tag for runner.SandboxSpec.Image.
	OutputImageTag string
	// LogSink receives build log bytes; falls back to Builder.DefaultLogSink, else discarded.
	LogSink io.Writer
}

// New constructs a Builder connected to the host Docker daemon with API version
// negotiation; envbuilderImage may be empty to use the default.
func New(envbuilderImage, cacheRepo string) (*Builder, error) {
	cli, err := client.New(
		client.FromEnv,
	)
	if err != nil {
		return nil, fmt.Errorf("envbuild: new docker client: %w", err)
	}
	b := newWithClient(cli, envbuilderImage, cacheRepo)
	b.RegistryHTTP = &http.Client{Timeout: registryDeleteTimeout}
	return b, nil
}

// newWithClient is the seam used by tests to inject a fake envbuilderDockerAPI.
func newWithClient(cli envbuilderDockerAPI, envbuilderImage, cacheRepo string) *Builder {
	img := envbuilderImage
	if img == "" {
		img = defaultEnvbuilderImage
	}
	return &Builder{
		cli:             cli,
		EnvbuilderImage: img,
		CacheRepo:       cacheRepo,
	}
}

// Build runs envbuilder for the given spec, then finalizes the pushed base image with Wardyn's
// runner tools, returning the built image (Ref = spec.OutputImageTag) on success. Fails closed with no CacheRepo or a
// non-zero exit code; the build container is always force-removed on exit, including on cancellation/timeout.
func (b *Builder) Build(ctx context.Context, spec BuildSpec) (Built, error) {
	if spec.OutputImageTag == "" {
		return Built{}, fmt.Errorf("envbuild: BuildSpec.OutputImageTag is required")
	}
	// Without a scheme allowlist, file://, ssh://, or ext::<cmd> transports
	// enable host file disclosure or RCE in the build container.
	if err := validateBuildInput(spec); err != nil {
		return Built{}, err
	}

	pushRepo, buildTag := b.newPushRef()
	return b.runBuildAndFinalize(ctx, buildEnv(spec, pushRepo), nil, nil, "", spec.LogSink, spec.OutputImageTag, buildTag)
}

// runBuildAndFinalize drives the container lifecycle shared by Build and BuildFromDevcontainerFiles:
// preflight, timeout, create/start/wait, always-force-remove, optional log streaming, and finalize.
// contextTar, when non-nil, is streamed into the container at contextTarDest before start (a bind
// mount cannot carry it). buildTag is this build's per-build push tag, so concurrent builds on one
// CacheRepo never collide; the image is pulled back by the digest the build pushed (pushedDigest).
func (b *Builder) runBuildAndFinalize(ctx context.Context, env []string, extraBinds []string, contextTar io.Reader, contextTarDest string, logSink io.Writer, outputTag, buildTag string) (Built, error) {
	// Registry PUSH is the only delivery path; fail closed with no registry set.
	if err := b.requireCacheRepo(); err != nil {
		return Built{}, err
	}
	// Preflight the finalize tool sources so a doomed build fails fast, not after minutes of building.
	toolsDir, err := b.validateToolsDir()
	if err != nil {
		return Built{}, err
	}
	insecure, err := b.effectiveRegistryInsecure()
	if err != nil {
		return Built{}, err
	}
	if insecure {
		env = append(env, "ENVBUILDER_INSECURE=true")
	}
	// Whatever the outcome, this build's tag is dead once Build returns: the output image is tagged
	// locally and nothing pulls the registry copy again.
	defer b.deletePushedTag(ctx, buildTag, insecure)

	timeout := b.BuildTimeout
	if timeout <= 0 {
		timeout = defaultBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Ensure envbuilder image is present; fail closed if the pull fails.
	if err := b.ensureImage(ctx, b.EnvbuilderImage); err != nil {
		return Built{}, err
	}

	cfg := &container.Config{
		Image:  b.EnvbuilderImage,
		Env:    env,
		Labels: map[string]string{envbuildContainerLabel: outputTag}, // reaper.go's orphan scan
		// envbuilder is the image entrypoint; Cmd is left nil intentionally.
	}
	hostCfg, err := b.hardenedHostConfig()
	if err != nil {
		return Built{}, err
	}
	hostCfg.Binds = append(hostCfg.Binds, extraBinds...)

	created, err := b.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg})
	if err != nil {
		return Built{}, fmt.Errorf("envbuild: create build container: %w", err)
	}
	containerID := created.ID
	defer b.liveBuilds.track(containerID)() // see reaper.go
	// A daemon that accepted the create but discarded a requested limit would run this untrusted build uncapped.
	// Builds always run with their caps, so they take no WARDYN_ALLOW_UNENFORCEABLE_CAPS override.
	if lims := dockerutil.DiscardedLimits(created.Warnings); len(lims) > 0 {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rmCancel()
		_, _ = b.cli.ContainerRemove(rmCtx, containerID, client.ContainerRemoveOptions{Force: true})
		return Built{}, fmt.Errorf("environment build refused: the Docker daemon discarded %s; builds always run with their caps: %w",
			strings.Join(lims, "; "), dockerutil.ErrCapsDiscarded)
	}
	if contextTar != nil {
		if _, err := b.cli.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
			DestinationPath: contextTarDest, Content: contextTar,
		}); err != nil {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer rmCancel()
			_, _ = b.cli.ContainerRemove(rmCtx, containerID, client.ContainerRemoveOptions{Force: true})
			return Built{}, fmt.Errorf("envbuild: stage build context: %w", err)
		}
	}

	// Always force-remove the build container even on cancellation or panic.
	defer func() {
		// Use a fresh background context: the parent ctx may already be done.
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rmCancel()
		_, _ = b.cli.ContainerRemove(rmCtx, containerID, client.ContainerRemoveOptions{Force: true})
	}()

	if _, err := b.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return Built{}, fmt.Errorf("envbuild: start build container: %w", err)
	}

	// Stream build logs concurrently while waiting for the container to finish.
	if logSink == nil {
		logSink = b.DefaultLogSink
	}
	var streamDone chan struct{}
	if logSink != nil {
		streamDone = make(chan struct{})
		go func() {
			defer close(streamDone)
			b.streamLogs(ctx, containerID, logSink)
		}()
		// Every return path must join this goroutine before returning: a caller reusing DefaultLogSink
		// for the next build would otherwise race this build's still-writing streamLogs.
		defer func() { <-streamDone }()
	}

	// Wait for the container to exit; v29 folds status+error into one ContainerWaitResult.
	wait := b.cli.ContainerWait(ctx, containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-ctx.Done():
		// Timeout or cancellation: the defer above removes the container.
		return Built{}, fmt.Errorf("envbuild: build cancelled or timed out: %w", ctx.Err())

	case waitErr := <-wait.Error:
		// The container may still be running: end the log stream the deferred join waits on.
		cancel()
		return Built{}, fmt.Errorf("envbuild: waiting for build container: %w", waitErr)

	case resp := <-wait.Result:
		if resp.Error != nil {
			return Built{}, fmt.Errorf("envbuild: build container error: %s", resp.Error.Message)
		}
		if resp.StatusCode != 0 {
			return Built{}, fmt.Errorf("envbuild: build failed with exit code %d", resp.StatusCode)
		}
	}

	// Join before finalize writes the same sink below (else the two race); ContainerLogs closes on its
	// own once the container stops, so this can't hang.
	if streamDone != nil {
		<-streamDone
	}

	// envbuilder has pushed the base; layer Wardyn's runner tools onto exactly the image it reported pushing.
	// pullParent=true: the base was just pushed, so finalize must pull it fresh.
	digest, err := b.pushedDigest(ctx, containerID)
	if err != nil {
		return Built{}, err
	}
	baseRef := b.pushedBaseRef(digest)
	release, err := b.holdPushedBase(ctx, baseRef)
	if err != nil {
		return Built{}, err
	}
	defer release()
	return b.finalizeImage(ctx, baseRef, outputTag, toolsDir, logSink, true)
}

// baseUse is one pushed base's local reference: the builds that use it, 0 while the last one's removal of it runs,
// and gone, closed once that removal is over.
type baseUse struct {
	users int
	gone  chan struct{}
}

// holdPushedBase counts a build that uses baseRef locally until the returned func ends it. Builds that pushed an
// identical image pull the same digest, so only the last one drops the reference; a build that starts meanwhile
// waits for that, as long as its ctx lasts, and then pulls again. baseMu is never held through the daemon call, so a
// slow removal delays no build of another image.
func (b *Builder) holdPushedBase(ctx context.Context, baseRef string) (func(), error) {
	for {
		b.baseMu.Lock()
		use := b.baseUses[baseRef]
		if use == nil {
			use = &baseUse{gone: make(chan struct{})}
			if b.baseUses == nil {
				b.baseUses = map[string]*baseUse{}
			}
			b.baseUses[baseRef] = use
		} else if use.users == 0 {
			b.baseMu.Unlock()
			select {
			case <-use.gone:
				continue
			case <-ctx.Done():
				return nil, fmt.Errorf("envbuild: build cancelled or timed out while an earlier build's copy of the same image was removed: %w", ctx.Err())
			}
		}
		use.users++
		b.baseMu.Unlock()
		return func() { b.releasePushedBase(ctx, baseRef, use) }, nil
	}
}

func (b *Builder) releasePushedBase(ctx context.Context, baseRef string, use *baseUse) {
	b.baseMu.Lock()
	use.users--
	last := use.users == 0
	b.baseMu.Unlock()
	if !last {
		return
	}
	b.untagPerBuildBase(ctx, baseRef)
	b.baseMu.Lock()
	delete(b.baseUses, baseRef)
	b.baseMu.Unlock()
	close(use.gone)
}

// untagPerBuildBase drops the local reference finalize pulled its FROM base under (docker rmi only untags;
// shared layers and the output tag stay intact), else every build leaves one pinning a base image
// against prune. Best-effort, run on the failed path too, and detached from ctx with its own short bound.
func (b *Builder) untagPerBuildBase(ctx context.Context, baseRef string) {
	if strings.TrimSpace(baseRef) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), perBuildBaseUntagTimeout)
	defer cancel()
	if _, err := b.cli.ImageRemove(ctx, baseRef, client.ImageRemoveOptions{}); err != nil {
		slog.Debug("envbuild: could not untag the per-build base image (left for the next prune)",
			slog.String("ref", baseRef), slog.String("error", err.Error()))
	}
}

// deletePushedTag removes this build's per-build tag from the cache registry (Distribution's
// DELETE /v2/<repo>/manifests/<tag>, which drops the tag and only the tag, so a sibling build that
// pushed the identical image under its own tag keeps working). Without it every build leaves one
// more tag in the registry for good. Best-effort: the registry is tried at CacheRepo's address
// (the compose service name, reachable from a containerized wardynd) and at WARDYN_ENVBUILD_PUSHED_REF's
// (the host-side address, reachable from a host-mode one); an external registry that needs
// credentials refuses, and the tag stays. Deleting the tag frees no disk by itself: the registry
// reclaims blobs only on garbage collection (docs/ENVBUILD.md "Cache registry").
func (b *Builder) deletePushedTag(ctx context.Context, tag string, insecure bool) {
	if b.RegistryHTTP == nil || tag == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	scheme := "https"
	if insecure {
		scheme = "http"
	}
	tried := map[string]bool{}
	for _, repoRef := range []string{b.CacheRepo, os.Getenv(envPushedRef)} {
		repoRef = strings.TrimSpace(repoRef)
		host, repo, ok := strings.Cut(repoRef, "/")
		if !ok || tried[repoRef] {
			continue
		}
		tried[repoRef] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, scheme+"://"+host+"/v2/"+repo+"/manifests/"+tag, nil)
		if err != nil {
			continue
		}
		resp, err := b.RegistryHTTP.Do(req)
		if err != nil {
			slog.Debug("envbuild: could not reach the cache registry to delete the per-build tag",
				slog.String("repo", repoRef), slog.String("error", err.Error()))
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNotFound {
			return
		}
		slog.Debug("envbuild: the cache registry refused to delete the per-build tag (left in place)",
			slog.String("repo", repoRef), slog.Int("status", resp.StatusCode))
	}
}

// registryDeleteTimeout bounds each tag-delete request.
const registryDeleteTimeout = 5 * time.Second

// perBuildBaseUntagTimeout bounds the best-effort untag above: long enough for a daemon round-trip, short enough that a wedged daemon cannot hold a build.
const perBuildBaseUntagTimeout = 30 * time.Second

// FinalizeBase is the Bring-Your-Own-Image path: wrap an arbitrary user-supplied base image with
// Wardyn's runner tools, with no untrusted-code build container and no registry push — just a
// host-side FROM+COPY, so it is wrap-only (assertWrapSafeBase refuses ONBUILD triggers). The base is
// pulled only if absent; baseRef may be a mutable tag or digest-pinned (pinning honored, not enforced).
// forcePull pulls the base again even when it is present (a refresh): a pull failure fails the wrap.
func (b *Builder) FinalizeBase(ctx context.Context, baseRef, outputTag string, logSink io.Writer, forcePull bool) (Built, error) {
	toolsDir, err := b.validateToolsDir()
	if err != nil {
		return Built{}, err
	}
	// Same timeout ceiling as runBuildAndFinalize, needed since a caller may detach from request cancellation.
	timeout := b.BuildTimeout
	if timeout <= 0 {
		timeout = defaultBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ensure := b.ensureImage
	if forcePull {
		ensure = func(ctx context.Context, ref string) error { return dockerutil.PullImage(ctx, b.cli, ref, "envbuild") }
	}
	if err := ensure(ctx, baseRef); err != nil {
		return Built{}, baseUnavailable(baseRef, forcePull, err)
	}
	if logSink == nil {
		logSink = b.DefaultLogSink
	}
	// pullParent=false: the base is already present locally (ensured or force-pulled above); a registry pull here would fail for a local-only or digest-pinned user image.
	return b.finalizeImage(ctx, baseRef, outputTag, toolsDir, logSink, false)
}

// baseUnavailable is the failure when FinalizeBase cannot get its base. A refresh pulls the base again, so
// a base that exists only on this host fails it, and the hint to pre-pull would not help that.
func baseUnavailable(baseRef string, forcePull bool, err error) error {
	if forcePull {
		return fmt.Errorf("envbuild: BYOI base image %q could not be pulled again for the refresh: %w "+
			"(a base image that exists only on this host has no registry copy to pull, so it cannot be refreshed; build the workspace without a refresh to wrap the local image)", baseRef, err)
	}
	return fmt.Errorf("envbuild: BYOI base image %q not pullable/present: %w "+
		"(pre-pull a private image on the host with `docker pull`)", baseRef, err)
}

// hardenedHostConfig builds the Docker HostConfig for the build container: locked-down network
// (default "none"), dropped privileges/capabilities, resource caps, and an optional writable-layer
// size cap. No Docker socket is ever mounted.
//
// Returns an error when an env-tunable cap is unparseable, rather than silently substituting a default.
func (b *Builder) hardenedHostConfig() (*container.HostConfig, error) {
	mem, err := b.effectiveMemoryBytes()
	if err != nil {
		return nil, err
	}
	cpus, err := b.effectiveNanoCPUs()
	if err != nil {
		return nil, err
	}
	maxCtx, err := b.effectiveMaxContextBytes()
	if err != nil {
		return nil, err
	}
	pids := defaultBuildPidsLimit // no env override, unlike its siblings
	hostCfg := &container.HostConfig{
		AutoRemove: false, // we remove explicitly via defer to always force-remove.

		// Default "none" denies untrusted RUN/feature code any reachability; opting in (Builder.BuildNetwork) also gives RUN steps that network.
		NetworkMode: container.NetworkMode(b.effectiveBuildNetwork()),

		// Drop all privileges, then add back only the file-ownership caps envbuilder/kaniko needs to
		// unpack base layers and apply devcontainer features (chown/chmod/setuid bits); no-new-privileges blocks setuid escalation.
		SecurityOpt: []string{"no-new-privileges"},
		CapDrop:     []string{"ALL"},
		CapAdd: []string{
			"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID",
			"SETGID", "SETUID", "SETFCAP", "MKNOD",
		},

		// Resource caps bound the DoS/blast-radius surface of untrusted build code. Always requested; the create response is checked for a discarded limit (a swap-only "limited without swap" warning is not).
		Resources: container.Resources{
			Memory:     mem,
			MemorySwap: mem, // == Memory disables swap growth on top of the RAM cap
			NanoCPUs:   cpus,
			PidsLimit:  &pids,
		},
	}

	// Optional disk/context bound on the writable layer. Off by default: StorageOpt "size" needs a quota-capable storage driver, so operators opt in.
	if maxCtx > 0 {
		hostCfg.StorageOpt = map[string]string{"size": strconv.FormatInt(maxCtx, 10)}
	}

	return hostCfg, nil
}

// effectiveBuildNetwork resolves the build-container network mode: the Builder.BuildNetwork field, else WARDYN_ENVBUILD_BUILD_NETWORK, else "none".
func (b *Builder) effectiveBuildNetwork() string {
	if v := strings.TrimSpace(b.BuildNetwork); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv(envBuildNetwork)); v != "" {
		return v
	}
	return defaultBuildNetwork
}

// effectiveRegistryInsecure resolves whether envbuilder should skip TLS verification
// (ENVBUILDER_INSECURE). Unset/empty is false; unparseable is an error, never a silent false.
func (b *Builder) effectiveRegistryInsecure() (bool, error) {
	v := strings.TrimSpace(os.Getenv(envRegistryInsecure))
	if v == "" {
		return false, nil
	}
	insecure, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("envbuild: %s=%q is not a valid bool", envRegistryInsecure, v)
	}
	return insecure, nil
}

// effectiveMemoryBytes resolves the build-container memory cap.
func (b *Builder) effectiveMemoryBytes() (int64, error) {
	mb, err := envInt64(envBuildMemoryMB)
	if err != nil {
		return 0, err
	}
	if mb > 0 {
		return mibToBytes(envBuildMemoryMB, mb)
	}
	return defaultBuildMemoryBytes, nil
}

// effectiveNanoCPUs resolves the build-container CPU cap (1e9 == 1 CPU).
func (b *Builder) effectiveNanoCPUs() (int64, error) {
	c, err := envFloat(envBuildCPUs)
	if err != nil {
		return 0, err
	}
	if c > 0 {
		// A value under one nano-CPU would convert to 0, which Docker reads as no limit.
		if n := c * 1e9; n >= 1 && n < 1<<63 {
			return int64(n), nil
		}
		return 0, fmt.Errorf("envbuild: invalid %s=%v: want at least 1e-9 and a count that fits in nano-CPUs", envBuildCPUs, c)
	}
	return defaultBuildNanoCPUs, nil
}

// effectiveMaxContextBytes resolves the optional writable-layer size cap. Zero
// (the default) means no StorageOpt size limit is applied.
func (b *Builder) effectiveMaxContextBytes() (int64, error) {
	mb, err := envInt64(envMaxContextMB)
	if err != nil {
		return 0, err
	}
	if mb > 0 {
		return mibToBytes(envMaxContextMB, mb)
	}
	return 0, nil
}

// mibToBytes converts a MiB cap to bytes. A count past int64 bytes would wrap to zero, which Docker reads
// as no limit, or to a negative size.
func mibToBytes(key string, mb int64) (int64, error) {
	if mb > math.MaxInt64>>20 {
		return 0, fmt.Errorf("envbuild: invalid %s=%d: too large to express in bytes", key, mb)
	}
	return mb << 20, nil
}

// envInt64 parses a non-negative int64 from env key. Unset/empty is 0 ("not configured"); a present but unparseable/negative value is an error, never 0.
func envInt64(key string) (int64, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("envbuild: invalid %s=%q: want a non-negative integer", key, v)
	}
	return n, nil
}

// envFloat parses a non-negative float64 from env key. Same contract as envInt64: unset/empty is 0, bad input is an error.
func envFloat(key string) (float64, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("envbuild: invalid %s=%q: want a non-negative number", key, v)
	}
	// ParseFloat rounds a nonzero value too small for float64 (1e-350) to 0, which would read as unset.
	if f == 0 && hasNonzeroDigit(v) {
		return 0, fmt.Errorf("envbuild: invalid %s=%q: too small to express; want 0 or a larger number", key, v)
	}
	return f, nil
}

// hasNonzeroDigit reports whether the mantissa of a number ParseFloat accepted has a digit other than 0.
func hasNonzeroDigit(v string) bool {
	m := strings.ToLower(strings.TrimLeft(v, "+-"))
	if h, ok := strings.CutPrefix(m, "0x"); ok {
		m, _, _ = strings.Cut(h, "p")
	} else {
		m, _, _ = strings.Cut(m, "e")
	}
	return strings.Trim(m, "0._") != ""
}

// ErrRefUnsupported refuses a devcontainer build that names a git ref. The pinned envbuilder (defaultEnvbuilderImage) has
// no ref option and builds the repository's default branch whatever is asked, so a named branch, tag or commit is
// refused rather than built from the wrong source.
var ErrRefUnsupported = errors.New("envbuild: a devcontainer build can't use a branch, tag or commit yet: the image builder always builds the repository's default branch. Remove the ref to build the default branch, or point the repository URL at a repository whose default branch is the one you want")

// ErrDevcontainerPathUnsupported refuses a devcontainer build that names a devcontainer.json path. The pinned
// envbuilder ignores the path option and reads the repository's default devcontainer, so a named path is refused
// rather than built from the wrong file.
var ErrDevcontainerPathUnsupported = errors.New("envbuild: a devcontainer build can't use a devcontainer path yet: the image builder always reads the repository's default devcontainer. Remove the path to build the default one")

// validateBuildInput enforces a scheme allowlist on the caller-supplied git URL/ref: file://,
// ext::<cmd>, and ssh:// transports enable host file disclosure, RCE, or key abuse, and git:// is
// unauthenticated, so the network path could replace what the build runs. Only https:// clones are
// permitted; a ref or a devcontainer path is refused outright.
func validateBuildInput(spec BuildSpec) error {
	// Bound every caller-supplied string so a pathological spec cannot smuggle a huge/crafted value into envbuilder's environment or git's argv.
	for _, f := range []struct{ name, val string }{
		{"RepoURL", spec.RepoURL},
		{"Ref", spec.Ref},
		{"DevcontainerPath", spec.DevcontainerPath},
		{"OutputImageTag", spec.OutputImageTag},
	} {
		if len(f.val) > maxBuildInputLen {
			return fmt.Errorf("envbuild: %s exceeds the %d-byte input bound", f.name, maxBuildInputLen)
		}
	}

	// The output tag reaches envbuilder's env and the finalize Dockerfile, so it must pass the same validateGeneratedTag check as the generated-files path.
	if err := validateGeneratedTag(spec.OutputImageTag); err != nil {
		return err
	}

	u := spec.RepoURL
	if u == "" {
		return fmt.Errorf("envbuild: BuildSpec.RepoURL is required")
	}
	if strings.ContainsAny(u, " \t\r\n\x00") {
		return fmt.Errorf("envbuild: RepoURL contains illegal whitespace/control characters")
	}
	if !strings.HasPrefix(strings.ToLower(u), "https://") {
		return fmt.Errorf("envbuild: RepoURL scheme not allowed (%q); only https:// clones are permitted "+
			"(git://, file://, ssh://, and ext:: transports are rejected): use the repository's https:// address", u)
	}
	// Reject `ext::`/`fd::`/any `<transport>::` helper smuggled past the prefix check, plus the scp-like `user@host:path` form git treats as ssh.
	if strings.Contains(u, "::") {
		return fmt.Errorf("envbuild: RepoURL must not contain a git transport-helper (\"::\") sequence")
	}
	if r := spec.Ref; r != "" {
		return fmt.Errorf("%w (asked for %q)", ErrRefUnsupported, r)
	}
	// The devcontainer path is read relative to the cloned repo root; constrain it to repo-relative with no ".." traversal so it cannot escape the tree.
	if p := spec.DevcontainerPath; p != "" {
		return fmt.Errorf("%w (asked for %q)", ErrDevcontainerPathUnsupported, p)
	}
	return nil
}

// validateRepoRelPath ensures a caller-supplied path stays inside the cloned repo: relative, no ".."
// traversal, no NUL/whitespace/leading-dash. Symlink resolution can't be checked host-side; see docs/ENVBUILD.md.
func validateRepoRelPath(field, p string) error {
	if strings.ContainsAny(p, " \t\r\n\x00") {
		return fmt.Errorf("envbuild: %s %q contains illegal whitespace/control characters", field, p)
	}
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("envbuild: %s %q must not start with '-'", field, p)
	}
	if strings.Contains(p, "\\") {
		return fmt.Errorf("envbuild: %s %q must use forward slashes (no backslash paths)", field, p)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("envbuild: %s %q must be relative to the repo root (no absolute path)", field, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("envbuild: %s %q must not contain a '..' path segment (traversal)", field, p)
		}
	}
	if clean := path.Clean(p); clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("envbuild: %s %q escapes the repo root (path traversal)", field, p)
	}
	return nil
}

// buildEnv constructs the envbuilder container environment from a BuildSpec (pure, so testable
// without a daemon). ENVBUILDER_INIT_SCRIPT="exit 0" makes the container exit after the push; without
// it envbuilder's default init ("sleep infinity") runs forever and ContainerWait hangs until timeout.
func buildEnv(spec BuildSpec, cacheRepo string) []string {
	env := []string{
		"ENVBUILDER_GIT_URL=" + spec.RepoURL,
		"ENVBUILDER_INIT_SCRIPT=exit 0",
	}
	if spec.Ref != "" {
		env = append(env, "ENVBUILDER_GIT_REF="+spec.Ref)
	}
	if spec.DevcontainerPath != "" {
		env = append(env, "ENVBUILDER_DEVCONTAINER_PATH="+spec.DevcontainerPath)
	}
	if cacheRepo != "" {
		env = append(env, "ENVBUILDER_CACHE_REPO="+cacheRepo)
		env = append(env, "ENVBUILDER_PUSH_IMAGE=true")
	}
	return env
}

// streamLogs attaches to the build container's log stream and copies to w. Best-effort: errors are
// silently swallowed. No TTY means ContainerLogs multiplexes stdout/stderr behind an 8-byte frame
// header; stdcopy strips it.
func (b *Builder) streamLogs(ctx context.Context, containerID string, w io.Writer) {
	rc, err := b.cli.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
	})
	if err != nil {
		return
	}
	defer rc.Close()
	_, _ = stdcopy.StdCopy(w, w, rc)
}

// ensureImage pulls ref if not already present locally; fails closed rather than building with an
// absent image. A digest-pinned ref is resolved by ImageInspect, not a list scan: the daemon's
// `repo:tag@sha256:…` spelling appears under neither RepoTags nor RepoDigests verbatim.
func (b *Builder) ensureImage(ctx context.Context, ref string) error {
	if strings.Contains(ref, "@sha256:") {
		_, err := b.cli.ImageInspect(ctx, ref)
		if err == nil {
			return nil
		}
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("envbuild: image inspect %q: %w", ref, err)
		}
		return dockerutil.PullImage(ctx, b.cli, ref, "envbuild")
	}
	res, err := b.cli.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return fmt.Errorf("envbuild: list images: %w", err)
	}
	for _, s := range res.Items {
		for _, tag := range s.RepoTags {
			if tag == ref {
				return nil
			}
		}
		for _, dig := range s.RepoDigests {
			if dig == ref {
				return nil
			}
		}
	}
	return dockerutil.PullImage(ctx, b.cli, ref, "envbuild")
}

// requireCacheRepo enforces that a registry repository is configured; without one a build cannot deliver an image and must fail closed.
func (b *Builder) requireCacheRepo() error {
	if strings.TrimSpace(b.CacheRepo) == "" {
		return errors.New("envbuild: refusing to build: no cache/registry repo configured. " +
			"Set WARDYN_ENVBUILD_CACHE_REPO (or -envbuild-cache-repo) to a writable OCI " +
			"registry repository — envbuilder pushes the built image there and Wardyn " +
			"finalizes it into a runnable local image")
	}
	return nil
}

// validateToolsDir resolves the runner-tools directory (Builder.ToolsDir, else WARDYN_ENVBUILD_TOOLS_DIR)
// and fails closed unless every required tool is present — the build-contract preflight.
func (b *Builder) validateToolsDir() (string, error) {
	dir := strings.TrimSpace(b.ToolsDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv(envToolsDir))
	}
	if dir == "" {
		return "", fmt.Errorf("envbuild: no runner-tools dir configured: set WARDYN_ENVBUILD_TOOLS_DIR "+
			"to a directory containing %s so the built image is runnable by the runner",
			strings.Join(requiredTools, ", "))
	}
	for _, name := range requiredTools {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("envbuild: required runner tool %q missing from tools dir %q: %w "+
				"(a built image without it cannot be exec'd/verified by the runner)", name, dir, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("envbuild: required runner tool %q in %q is a directory, not a file", name, dir)
		}
	}
	return dir, nil
}

// newPushRef returns a fresh per-build registry ref for this build's envbuilder push, plus the bare
// tag alone. Each build mints its own tag so concurrent builds sharing one CacheRepo never collide on
// a shared :latest. Empty CacheRepo returns ("", ""); requireCacheRepo fails the build closed first.
func (b *Builder) newPushRef() (pushRepo, tag string) {
	repo := strings.TrimSpace(b.CacheRepo)
	if repo == "" {
		return "", ""
	}
	tag = uuid.New().String()
	return repo + ":" + tag, tag
}

// pushedBaseRef is the registry reference the finalize stage pulls FROM: the image with this digest in
// whichever repository the host daemon reaches that registry at. WARDYN_ENVBUILD_PUSHED_REF overrides
// only the repository address.
func (b *Builder) pushedBaseRef(digest string) string {
	repo := cmp.Or(strings.TrimSpace(os.Getenv(envPushedRef)), strings.TrimSpace(b.CacheRepo))
	return repo + "@" + digest
}

// finalizeInput is one finalize stage's input: the base it builds FROM, the base digest it records, and the
// build context (the generated Dockerfile, the gitconfig and the tools).
type finalizeInput struct {
	from, baseDigest string
	context          []byte
}

// finalizeImage runs the second-stage build: FROM the pushed image, COPY Wardyn's runner tools onto
// PATH, tag as outputTag. Only FROM+COPY on the host daemon — no untrusted RUN — so it needs no build
// sandbox. pullBase pulls fresh before the wrap; BYOI passes false since ensureImage already made the base present.
func (b *Builder) finalizeImage(ctx context.Context, baseRef, outputTag, toolsDir string, logSink io.Writer, pullBase bool) (Built, error) {
	in, err := b.prepareFinalize(ctx, baseRef, toolsDir, pullBase)
	if err != nil {
		return Built{}, err
	}
	return b.runFinalize(ctx, in, outputTag, nil, logSink)
}

// prepareFinalize checks and pulls the base as finalizeImage does, runs the wrap-safety preflight, and builds the
// finalize context in memory.
func (b *Builder) prepareFinalize(ctx context.Context, baseRef, toolsDir string, pullBase bool) (finalizeInput, error) {
	if strings.ContainsAny(baseRef, " \t\r\n\x00") {
		return finalizeInput{}, fmt.Errorf("envbuild: finalize base ref %q contains illegal whitespace/control characters", baseRef)
	}
	// Pull here (not via ImageBuild's PullParent) so the ONBUILD preflight below inspects the exact image the wrap build resolves as FROM (avoids TOCTOU).
	if pullBase {
		if err := dockerutil.PullImage(ctx, b.cli, baseRef, "envbuild"); err != nil {
			return finalizeInput{}, err
		}
	}
	baseID, digestRef, err := b.assertWrapSafeBase(ctx, baseRef)
	if err != nil {
		return finalizeInput{}, err
	}
	// Build FROM the image ID the preflight inspected: a BYOI tag is shared, and a refresh that pulls it again in
	// between must not hand the build an image the preflight never saw. The digest a BYOI image was pulled as, when
	// it has one, is the record of what was wrapped.
	baseDigest := ""
	if !pullBase && digestRef != "" {
		baseDigest = digestRef[strings.LastIndex(digestRef, "@")+1:]
	}
	tarCtx, err := buildFinalizeContext(baseID, toolsDir)
	if err != nil {
		return finalizeInput{}, err
	}
	data, err := io.ReadAll(tarCtx)
	if err != nil {
		return finalizeInput{}, fmt.Errorf("envbuild: read the finalize context: %w", err)
	}
	return finalizeInput{from: baseID, baseDigest: baseDigest, context: data}, nil
}

// runFinalize builds in under outputTag, with labels on the image (nil for none).
func (b *Builder) runFinalize(ctx context.Context, in finalizeInput, outputTag string, labels map[string]string, logSink io.Writer) (Built, error) {
	resp, err := b.cli.ImageBuild(ctx, bytes.NewReader(in.context), client.ImageBuildOptions{
		Tags:        []string{outputTag},
		Dockerfile:  "Dockerfile",
		Remove:      true,
		ForceRemove: true,
		Labels:      labels,
		// The base already passed the ONBUILD preflight above; re-pulling here would build from an image the preflight never saw.
		PullParent: false,
	})
	if err != nil {
		return Built{}, fmt.Errorf("envbuild: finalize image build (COPY runner tools): %w", err)
	}
	defer resp.Body.Close()
	// ImageBuild returns nil even on failure; the error arrives as {"error":...} in the response stream, so draining it is how failure is detected.
	id, err := drainBuildResponse(resp.Body, logSink)
	if err != nil {
		return Built{}, fmt.Errorf("envbuild: finalize image build failed: %w", err)
	}
	return Built{Ref: outputTag, ID: id, BaseDigest: in.baseDigest}, nil
}

// assertWrapSafeBase enforces the wrap-only contract: wrapping adds layers, it never executes
// base-controlled code on the host. A Docker ONBUILD trigger fires host-side when the image is used
// as a FROM, so a hostile BYOI base with `ONBUILD RUN curl … | sh` is build-time RCE; Docker cannot
// suppress or report triggers, so refusing the base is the only fail-closed move. Checking only the
// direct base suffices: ONBUILD fires one level down and children don't inherit it. It returns the
// inspected image's ID, which the wrap builds FROM, and fails closed when the daemon reports none.
func (b *Builder) assertWrapSafeBase(ctx context.Context, baseRef string) (id, digestRef string, err error) {
	res, err := b.cli.ImageInspect(ctx, baseRef)
	if err != nil {
		return "", "", fmt.Errorf("envbuild: inspect base image %q before wrapping: %w", baseRef, err)
	}
	if !imageIDPattern.MatchString(res.ID) {
		return "", "", fmt.Errorf("envbuild: inspect base image %q before wrapping: the daemon reported image ID %q, not sha256:<64 hex>, so the wrap cannot be bound to the image checked", baseRef, res.ID)
	}
	if res.Config != nil && len(res.Config.OnBuild) > 0 {
		return "", "", fmt.Errorf("envbuild: refusing to wrap base image %q: it declares %d ONBUILD trigger(s) "+
			"(first: %q). ONBUILD instructions execute on the HOST Docker daemon during the wrap "+
			"build — outside every confinement tier — so wrapping such a base would run "+
			"image-controlled code on the host. Resolve the triggers in an image you build "+
			"yourself (a Dockerfile with `FROM %s` fires them at YOUR build time) and pass that "+
			"image instead", baseRef, len(res.Config.OnBuild), res.Config.OnBuild[0], baseRef)
	}
	return res.ID, repoDigestFor(baseRef, res.RepoDigests), nil
}

// drainBuildResponse consumes the daemon's JSON build-output stream, forwarding human-readable
// "stream" text to logSink (if any) and returning the first build error reported in the stream, else the
// image ID of the last {"aux":{"ID":...}} message ("" when the stream carried none).
func drainBuildResponse(body io.Reader, logSink io.Writer) (id string, err error) {
	dec := json.NewDecoder(body)
	for {
		var msg struct {
			Stream      string `json:"stream"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
			Aux struct {
				ID string `json:"ID"`
			} `json:"aux"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return id, nil
			}
			return "", fmt.Errorf("decode build stream: %w", err)
		}
		if logSink != nil && msg.Stream != "" {
			_, _ = io.WriteString(logSink, msg.Stream)
		}
		if msg.Error != "" {
			return "", errors.New(msg.Error)
		}
		if msg.ErrorDetail.Message != "" {
			return "", errors.New(msg.ErrorDetail.Message)
		}
		if msg.Aux.ID != "" {
			id = msg.Aux.ID
		}
	}
}
