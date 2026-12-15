// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/containerd/errdefs"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/envbuild"
)

// envBuilderAdapter adapts *envbuild.Builder to api.ImageBuilder. The envbuild
// package is build-tagged "docker" (it imports the docker client), so this seam
// keeps the control-plane default build free of target-specific code.
type envBuilderAdapter struct {
	b *envbuild.Builder
}

var (
	_ api.ImageBuilder        = envBuilderAdapter{}
	_ api.ImageBuildSweeper   = envBuilderAdapter{}
	_ api.ImageIdentifier     = envBuilderAdapter{}
	_ api.ReusingImageBuilder = envBuilderAdapter{}
	_ api.ReuseImageReclaimer = envBuilderAdapter{}
)

// builtImage maps the builder's result to the api's.
func builtImage(b envbuild.Built, err error) (api.BuiltImage, error) {
	return api.BuiltImage{Ref: b.Ref, ID: b.ID, BaseDigest: b.BaseDigest, PinFile: b.PinFile}, err
}

func (e envBuilderAdapter) BuildDevcontainer(ctx context.Context, repoURL, ref, outputTag string, logSink io.Writer) (api.BuiltImage, error) {
	sink, flush := buildLogSink(logSink)
	defer flush()
	return builtImage(e.b.Build(ctx, envbuild.BuildSpec{
		RepoURL:        repoURL,
		Ref:            ref,
		OutputImageTag: outputTag,
		LogSink:        sink,
	}))
}

// BuildFromDevcontainerFiles builds a per-workspace image from generated
// devcontainer files (workspacescan.GenerateDevcontainer's output) via the
// git-free local-context envbuilder path. Same hardened builder, no git URL.
func (e envBuilderAdapter) BuildFromDevcontainerFiles(ctx context.Context, files map[string]string, outputTag string, logSink io.Writer) (api.BuiltImage, error) {
	sink, flush := buildLogSink(logSink)
	defer flush()
	return builtImage(e.b.BuildFromDevcontainerFiles(ctx, files, outputTag, sink))
}

// FinalizeBase wraps a user-supplied base image (BYOI) with the runner tools +
// a cleared ENTRYPOINT via the trusted finalize stage.
func (e envBuilderAdapter) FinalizeBase(ctx context.Context, baseRef, outputTag string, logSink io.Writer, forcePull bool) (api.BuiltImage, error) {
	sink, flush := buildLogSink(logSink)
	defer flush()
	return builtImage(e.b.FinalizeBase(ctx, baseRef, outputTag, sink, forcePull))
}

// reuseOf is the builder's form of the api's reuse.
func reuseOf(r api.ImageReuse) envbuild.Reuse {
	return envbuild.Reuse{Scope: r.Scope, Hold: r.Hold, Announce: r.Announce}
}

// FinalizeBaseReused satisfies api.ReusingImageBuilder.
func (e envBuilderAdapter) FinalizeBaseReused(ctx context.Context, baseRef string, reuse api.ImageReuse, logSink io.Writer) (api.BuiltImage, bool, error) {
	sink, flush := buildLogSink(logSink)
	defer flush()
	b, reused, err := e.b.FinalizeBaseReused(ctx, baseRef, reuseOf(reuse), sink)
	built, err := builtImage(b, err)
	return built, reused, err
}

// ListReuseImages satisfies api.ReuseImageReclaimer.
func (e envBuilderAdapter) ListReuseImages(ctx context.Context) ([]api.ReuseImage, error) {
	imgs, err := e.b.ListReuseImages(ctx)
	out := make([]api.ReuseImage, 0, len(imgs))
	for _, im := range imgs {
		out = append(out, api.ReuseImage{Ref: im.Ref, Created: im.Created})
	}
	return out, err
}

// RemoveReuseImage satisfies api.ReuseImageReclaimer.
func (e envBuilderAdapter) RemoveReuseImage(ctx context.Context, ref string) error {
	return e.b.RemoveReuseImage(ctx, ref)
}

// LocalImage satisfies api.ImageIdentifier.
func (e envBuilderAdapter) LocalImage(ctx context.Context, ref string) (string, bool, error) {
	return e.b.LocalImageID(ctx, ref)
}

// RemoteDigest satisfies api.ImageIdentifier; a manifest the registry does not have
// is api.ErrRemoteDigestNotFound, any other failure passes through.
func (e envBuilderAdapter) RemoteDigest(ctx context.Context, ref string) (string, error) {
	d, err := e.b.RemoteDigest(ctx, ref)
	if errdefs.IsNotFound(err) {
		return "", fmt.Errorf("%w: %w", api.ErrRemoteDigestNotFound, err)
	}
	return d, err
}

// SweepOrphanedBuilds satisfies api.ImageBuildSweeper: force-removes build
// containers left behind by a crashed or restarted process. Wired into
// api.Server.ReconcileOnBoot via a type assertion — envbuild is docker-tagged
// and api must stay target-agnostic, so the capability is optional.
func (e envBuilderAdapter) SweepOrphanedBuilds(ctx context.Context) error {
	return e.b.SweepOrphanedBuilds(ctx)
}

// buildLogSink is one build's log sink: a line writer of its own that forwards
// the build's output to slog, teed with the caller-supplied per-call sink (e.g.
// the wizard Build step's in-memory ring, threaded down from api.ImageBuilder)
// so a caller watching one build is ADDITIVE to the operator logs. The returned
// flush emits the build's final unfinished line and is deferred by the caller,
// so no fragment waits for another build's output to complete it.
func buildLogSink(logSink io.Writer) (io.Writer, func()) {
	w := &slogLineWriter{}
	if logSink == nil {
		return w, w.Flush
	}
	return io.MultiWriter(logSink, w), w.Flush
}

// slogLineWriter forwards one build's output lines to slog so a failed build's
// reason lands in wardynd's own logs instead of vanishing with the removed
// container (without it, only "exit code 1" survives). Each build has its own
// (buildLogSink), so concurrent builds never share a pending line; mu guards buf
// because the build's log stream and its Flush are different goroutines.
type slogLineWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (w *slogLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			slog.Info("envbuild: " + line)
		}
		w.buf = w.buf[i+1:]
	}
	// Build output is untrusted and can be one endless line: flush a line that
	// outgrows the cap rather than hold it, or it grows wardynd's memory without
	// bound (internal/api's buildLogWriter applies the same cap to its own buffer).
	if len(w.buf) > maxSlogLineBytes {
		slog.Info("envbuild: " + strings.TrimSpace(string(w.buf)))
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

// Flush emits the pending partial line, if any, once.
func (w *slogLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if line := strings.TrimSpace(string(w.buf)); line != "" {
		slog.Info("envbuild: " + line)
	}
	w.buf = nil
}

// maxSlogLineBytes caps slogLineWriter's pending partial line.
const maxSlogLineBytes = 8 << 10

// newEnvBuilder constructs the devcontainer image builder. Compiled only with
// `-tags docker`. The builder runs daemonless: envbuilder pushes to the registry
// (cacheRepo) and Wardyn finalizes the image locally, so a missing cacheRepo
// fails closed.
func newEnvBuilder(envbuilderImage, cacheRepo string) (api.ImageBuilder, error) {
	b, err := envbuild.New(envbuilderImage, cacheRepo)
	if err != nil {
		return nil, err
	}
	return envBuilderAdapter{b: b}, nil
}
