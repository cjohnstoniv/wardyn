// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// refRefusingBuilder counts BuildDevcontainer calls and, like the image builder, refuses any build that names a ref.
type refRefusingBuilder struct {
	fakeDevcontainerBuilder
	calls atomic.Int32
}

func (b *refRefusingBuilder) BuildDevcontainer(ctx context.Context, url, ref, tag string, w io.Writer) (BuiltImage, error) {
	b.calls.Add(1)
	if ref != "" {
		return BuiltImage{}, errors.New("the builder cannot build a ref")
	}
	return b.fakeDevcontainerBuilder.BuildDevcontainer(ctx, url, ref, tag, w)
}

// refRefusalFixture is a pending run, a store that keeps the failure hint, an audit recorder and the counting
// builder, over a workspace whose one repository source carries its own devcontainer.
func refRefusalFixture(t *testing.T, ref, cachedImage string) (*Server, *hintPinStore, *recRecorder, *refRefusingBuilder, types.AgentRun, types.Workspace) {
	t.Helper()
	srv, st, _, run := pinFixture(t, nil)
	hs := &hintPinStore{pinStore: st}
	b := &refRefusingBuilder{fakeDevcontainerBuilder: fakeDevcontainerBuilder{tag: "wardyn-workspace/built:1"}}
	rec := &recRecorder{}
	srv.cfg.Store, srv.cfg.ImageBuilder, srv.cfg.Audit = hs, b, rec
	src := types.WorkspaceSource{Type: types.WorkspaceSourceTypeRepo, Source: "https://github.com/acme/widgets", Ref: ref}
	profile := workspacescan.WorkspaceProfile{
		Languages: []string{"Go"}, Confidence: workspacescan.ConfidenceHigh, Source: workspacescan.SourceDeterministic,
		HasDevcontainer: true,
	}
	ws := types.Workspace{ID: uuid.New(), Sources: []types.WorkspaceSource{src}, Profile: mustJSON(profile)}
	if cachedImage != "" {
		ws.ImageRef, ws.BuiltProfileHash = cachedImage, repoDevcontainerCacheKey(repoCloneURL(src.Source), ref)
	}
	return srv, hs, rec, b, run, ws
}

// wantRefRefusal checks the launch failed before dispatch, with the builder never called, the refusal in the
// failure hint, and one run.build failure row naming the ref.
func wantRefRefusal(t *testing.T, srv *Server, hs *hintPinStore, rec *recRecorder, b *refRefusingBuilder, run types.AgentRun, ws types.Workspace) {
	t.Helper()
	image, _, failed := srv.resolveCreateRunImage(t.Context(), createRunRequest{Agent: "codex-cli"}, run, []types.Workspace{ws})
	if !failed {
		t.Fatalf("the run launched on %q although its workspace's repository source names a ref", image)
	}
	if n := b.calls.Load(); n != 0 {
		t.Errorf("BuildDevcontainer calls = %d, want none: the ref is refused before the cache and the builder", n)
	}
	hs.wsMu.Lock()
	hint := hs.hint
	hs.wsMu.Unlock()
	if want := "the run's sandbox image could not be built: " + errWorkspaceRefUnsupported.Error(); hint != want {
		t.Errorf("failure hint = %q, want %q", hint, want)
	}
	row := findAudit(rec.snapshot(), run.ID, "run.build", "failure")
	if row == nil || !strings.Contains(string(row.Data), `"ref":"release-2.0"`) {
		t.Errorf("run.build failure row = %v, want one naming the ref release-2.0", row)
	}
}

// TestCreateRun_WorkspaceRefIsRefusedOnAWarmLegacyCache: an image cached under a ref was built from the default
// branch, so the cache is not read for a source that names a ref.
func TestCreateRun_WorkspaceRefIsRefusedOnAWarmLegacyCache(t *testing.T) {
	srv, hs, rec, b, run, ws := refRefusalFixture(t, "release-2.0", "wardyn-workspace/cached:abc")
	wantRefRefusal(t, srv, hs, rec, b, run, ws)
}

// TestCreateRun_WorkspaceRefIsRefusedOnACacheMiss: the builder's refusal used to leave an empty result, and the
// launch went on with the convention image.
func TestCreateRun_WorkspaceRefIsRefusedOnACacheMiss(t *testing.T) {
	srv, hs, rec, b, run, ws := refRefusalFixture(t, "release-2.0", "")
	wantRefRefusal(t, srv, hs, rec, b, run, ws)
}

// TestCreateRun_WorkspaceWithoutARefStillBuildsItsDevcontainer is the positive control: no ref, one build.
func TestCreateRun_WorkspaceWithoutARefStillBuildsItsDevcontainer(t *testing.T) {
	srv, _, _, b, run, ws := refRefusalFixture(t, "", "")
	image, _, failed := srv.resolveCreateRunImage(t.Context(), createRunRequest{Agent: "codex-cli"}, run, []types.Workspace{ws})
	if failed {
		t.Fatal("the run failed although its workspace's repository source names no ref")
	}
	if n := b.calls.Load(); n != 1 {
		t.Errorf("BuildDevcontainer calls = %d, want 1", n)
	}
	if image != "wardyn-workspace/built:1" {
		t.Errorf("image = %q, want the built tag", image)
	}
}
