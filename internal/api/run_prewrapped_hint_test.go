// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// prewrapHintStore answers GetBaseImageByRef from its one row, or with err.
type prewrapHintStore struct {
	unsupportedRunStore
	row types.BaseImageEntry
	err error
}

func (s *prewrapHintStore) GetBaseImageByRef(_ context.Context, _ string, ref string) (types.BaseImageEntry, error) {
	switch {
	case s.err != nil:
		return types.BaseImageEntry{}, s.err
	case ref != s.row.Image:
		return types.BaseImageEntry{}, store.ErrNotFound
	}
	return s.row, nil
}

// With no image builder, an image no prewrapped row names keeps the builder reason and leads with the way to
// register it (a digest is told to register it, a tag to pin it by digest first), but only where this control
// plane can check a prewrapped image. A row that is not ready, a store that cannot be read, and a substrate
// that checks nothing keep today's answers. The workspace door's refusal leads with the same hint.
func TestValidateImageBuildRequest_UnregisteredPrewrappedDigest(t *testing.T) {
	unregistered := "ghcr.io/acme/agent@sha256:" + strings.Repeat("ab", 32)
	waiting := "ghcr.io/acme/waiting@sha256:" + strings.Repeat("cd", 32)
	checker := &prewrapRunner{fakeRunner: &fakeRunner{}}
	for _, tc := range []struct {
		name   string
		image  string
		runner runner.Runner
		err    error
		reason string
		hint   bool
	}{
		{"an unregistered digest, checkable here", unregistered, checker, nil, reasonImageBuilderUnavailable, true},
		{"a substrate that checks nothing", unregistered, &fakeRunner{}, nil, reasonImageBuilderUnavailable, false},
		{"a checker that cannot check now", unregistered, &prewrapRunner{fakeRunner: &fakeRunner{}, unavailable: "no NetworkPolicy enforcement"}, nil, reasonImageBuilderUnavailable, false},
		{"a store that cannot be read", unregistered, checker, errors.New("connection refused"), reasonImageBuilderUnavailable, false},
		{"a tag, checkable here", "ghcr.io/acme/agent:1", checker, nil, reasonImageBuilderUnavailable, true},
		{"a tag, a substrate that checks nothing", "ghcr.io/acme/agent:1", &fakeRunner{}, nil, reasonImageBuilderUnavailable, false},
		{"a tag with a control character", "ghcr.io/acme/agent:1\nsecond line", checker, nil, reasonImageBuilderUnavailable, false},
		{"a tag over 512 bytes", "ghcr.io/acme/agent:" + strings.Repeat("a", 600), checker, nil, reasonImageBuilderUnavailable, false},
		{"a registered row not ready", waiting, checker, nil, reasonPrewrappedImageNotRegistered, false},
	} {
		h := newHarness(t)
		cfg := baseTestConfig(h, &prewrapHintStore{err: tc.err, row: types.BaseImageEntry{
			Kind: types.BaseImageKindPrewrapped, Image: waiting, Check: &types.BaseImageCheck{Status: types.BaseImageCheckChecking}}})
		cfg.Runner = tc.runner
		msg, reason := New(cfg).validateImageBuildRequest(context.Background(), createRunRequest{Image: tc.image})
		if reason != tc.reason {
			t.Errorf("%s: reason %q, want %q (%s)", tc.name, reason, tc.reason, msg)
			continue
		}
		hint := prewrappedHint(tc.image)
		if strings.HasPrefix(msg, hint) != tc.hint {
			t.Errorf("%s: hint given = %v, want %v: %s", tc.name, !tc.hint, tc.hint, msg)
		}
		if reason == reasonPrewrappedImageNotRegistered && msg != prewrappedNotReadyMsg("image "+tc.image) {
			t.Errorf("%s: an explicit image's not-ready refusal = %q, want it to name the reference", tc.name, msg)
		}
		if reason != reasonImageBuilderUnavailable {
			continue
		}
		if !tc.hint && strings.Contains(msg, tc.image) {
			t.Errorf("%s: the refusal echoes the image: %q", tc.name, msg)
		}
		if !strings.Contains(msg, "no image builder wired") {
			t.Errorf("%s: the builder text is gone: %s", tc.name, msg)
		}
		ws := workspaceNoBuilderMsg(msg, tc.image)
		plain := workspaceBaseImageNoBuilderMsg
		if strings.Contains(ws, tc.image) {
			t.Errorf("%s: the workspace refusal echoes the saved image: %q", tc.name, ws)
		}
		if want := plain; tc.hint {
			want = prewrappedHintFor(workspaceSavedImage, tc.image) + " " + workspacePrewrappedTail
			if ws != want {
				t.Errorf("%s: workspace refusal %q, want %q", tc.name, ws, want)
			}
		} else if ws != plain {
			t.Errorf("%s: workspace refusal changed: %q", tc.name, ws)
		}
	}
	h := newHarness(t)
	cfg := baseTestConfig(h, &prewrapHintStore{})
	cfg.Runner = checker
	msg, _ := New(cfg).validateImageBuildRequest(context.Background(), createRunRequest{Image: unregistered})
	if want := "Image " + unregistered +
		" is pinned by digest but is not registered as a prewrapped base image: if it is built FROM agent-base, an admin or security admin registers it " +
		"(POST /api/v1/base-images with kind \"prewrapped\", or Images in the console; a member asks one of them, " +
		"and for an image grant on the digest if the run needs one), then retry the run once the image passes its check. " +
		noImageBuilderClause; msg != want {
		t.Errorf("refusal =\n%s\nwant\n%s", msg, want)
	}
	const tag = "ghcr.io/acme/agent:1"
	msg, _ = New(cfg).validateImageBuildRequest(context.Background(), createRunRequest{Image: tag})
	if want := "Image " + tag + " is not pinned by digest, and a prewrapped base image is registered by its digest: " +
		"if it is built FROM agent-base, an admin or security admin registers it as <repository>@sha256:<digest> " +
		"(POST /api/v1/base-images with kind \"prewrapped\", or Images in the console; a member asks one of them, " +
		"and for an image grant on the digest if the run needs one), then run that digest once it passes its check. " + noImageBuilderClause; msg != want {
		t.Errorf("tag refusal =\n%s\nwant\n%s", msg, want)
	}
}

// prewrapDigestStore answers GetBaseImageByRef as the PG store does, from its rows (types.PrewrappedRowFor).
type prewrapDigestStore struct {
	unsupportedRunStore
	rows []types.BaseImageEntry
}

func (s *prewrapDigestStore) GetBaseImageByRef(_ context.Context, _ string, ref string) (types.BaseImageEntry, error) {
	if b, ok := types.PrewrappedRowFor(ref, s.rows); ok {
		return b, nil
	}
	return types.BaseImageEntry{}, store.ErrNotFound
}

// An image of a prewrapped row's repository and digest under another tag, or none, runs as that row once it is
// ready; one not ready is refused naming the row it is registered as; another digest or repository is a miss.
func TestPrewrappedRunImage_SameDigestOtherSpelling(t *testing.T) {
	d := "@sha256:" + strings.Repeat("ab", 32)
	ready := types.BaseImageEntry{Kind: types.BaseImageKindPrewrapped, Image: "ghcr.io/acme/agent" + d,
		Check: &types.BaseImageCheck{Status: types.BaseImageCheckReady, AcceptedArches: []string{"amd64"}}}
	waiting := types.BaseImageEntry{Kind: types.BaseImageKindPrewrapped, Image: "ghcr.io/acme/waiting:1" + d,
		Check: &types.BaseImageCheck{Status: types.BaseImageCheckChecking}}
	for _, tc := range []struct {
		name, ref, runs, refusal string
	}{
		{"a tag over a bare ready row", "ghcr.io/acme/agent:1" + d, ready.Image, ""},
		{"the exact spelling", ready.Image, ready.Image, ""},
		{"no tag over a tagged row not ready", "ghcr.io/acme/waiting" + d, "",
			prewrappedNotReadyMsg("image ghcr.io/acme/waiting" + d + " (registered as " + waiting.Image + ")")},
		{"the exact spelling not ready", waiting.Image, "", prewrappedNotReadyMsg("image " + waiting.Image)},
		{"another digest", "ghcr.io/acme/agent:1@sha256:" + strings.Repeat("cd", 32), "", ""},
		{"another repository", "ghcr.io/acme/other" + d, "", ""},
	} {
		h := newHarness(t)
		pw, refusal := New(baseTestConfig(h, &prewrapDigestStore{rows: []types.BaseImageEntry{ready, waiting}})).
			prewrappedRunImage(context.Background(), tc.ref)
		switch {
		case tc.runs != "" && (pw == nil || pw.Image != tc.runs || refusal != nil):
			t.Errorf("%s: row %+v, refusal %+v; want %s to run", tc.name, pw, refusal, tc.runs)
		case tc.refusal != "" && (pw != nil || refusal == nil || refusal.body.Reason != reasonPrewrappedImageNotRegistered || refusal.body.Error != tc.refusal):
			t.Errorf("%s: row %+v, refusal %+v; want %s: %q", tc.name, pw, refusal, reasonPrewrappedImageNotRegistered, tc.refusal)
		case tc.runs == "" && tc.refusal == "" && (pw != nil || refusal != nil):
			t.Errorf("%s: row %+v, refusal %+v; want a miss", tc.name, pw, refusal)
		}
	}
}

// prewrapAttachStore is prewrapDigestStore, recording the base image rows a workspace write upserts.
type prewrapAttachStore struct {
	prewrapDigestStore
	upserted []types.BaseImageEntry
}

func (s *prewrapAttachStore) UpsertBaseImage(_ context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error) {
	s.upserted = append(s.upserted, b)
	return b, nil
}

// A workspace attaches only to a prewrapped row spelled exactly as its base image. A registry image under a
// sibling spelling of a row's digest keeps its own row, as typed, whether or not that row is ready; the exact
// spelling not ready is not registered, even beside a ready sibling; a prewrapped base naming only a sibling
// spelling is told to name the registered one.
func TestUpsertAndAttach_PrewrappedOnlyByExactSpelling(t *testing.T) {
	d := "@sha256:" + strings.Repeat("ab", 32)
	bare := types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Image: "ghcr.io/acme/agent" + d,
		Check: &types.BaseImageCheck{Status: types.BaseImageCheckReady, AcceptedArches: []string{"amd64"}}}
	typed := "ghcr.io/acme/agent:1" + d
	checking := &types.BaseImageCheck{Status: types.BaseImageCheckChecking}
	bareWaiting := types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Image: bare.Image, Check: checking}
	typedWaiting := types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Image: typed, Check: checking}
	if !errors.Is(errPrewrappedOtherSpelling, errPrewrappedNotRegistered) {
		t.Fatal("the other-spelling refusal does not answer as prewrapped_image_not_registered")
	}
	for _, tc := range []struct {
		name, kind, image, stored string
		attached                  bool
		err                       error
		rows                      []types.BaseImageEntry // nil: the ready bare row alone
	}{
		{"the exact prewrapped spelling", types.BaseImageKindPrewrapped, bare.Image, "", true, nil, nil},
		{"the exact spelling as a registry image", "registry", bare.Image, "", true, nil, nil},
		{"a registry image under a sibling spelling", "registry", typed, typed, false, nil, nil},
		{"a prewrapped base under a sibling spelling", types.BaseImageKindPrewrapped, typed, "", false, errPrewrappedOtherSpelling, nil},
		{"a registry image beside a sibling not ready", "registry", typed, typed, false, nil, []types.BaseImageEntry{bareWaiting}},
		{"the exact spelling not ready as a registry image", "registry", typed, "", false, errPrewrappedNotRegistered, []types.BaseImageEntry{typedWaiting}},
		{"the exact spelling not ready beside a ready sibling", "registry", typed, "", false, errPrewrappedNotRegistered,
			[]types.BaseImageEntry{bare, typedWaiting}},
		{"a prewrapped base beside a sibling not ready", types.BaseImageKindPrewrapped, typed, "", false, errPrewrappedOtherSpelling,
			[]types.BaseImageEntry{bareWaiting}},
	} {
		h := newHarness(t)
		rows := tc.rows
		if rows == nil {
			rows = []types.BaseImageEntry{bare}
		}
		st := &prewrapAttachStore{prewrapDigestStore: prewrapDigestStore{rows: rows}}
		_, id, err := New(baseTestConfig(h, st)).upsertAndAttach(httptest.NewRequest(http.MethodPost, "/", nil), nil,
			&types.WorkspaceBaseImage{Kind: tc.kind, Image: tc.image}, nil)
		if err != tc.err { //nolint:errorlint // the exact refusal: errPrewrappedOtherSpelling also unwraps to errPrewrappedNotRegistered
			t.Errorf("%s: err %v, want %v", tc.name, err, tc.err)
			continue
		}
		if attached := id != nil && *id == bare.ID; attached != tc.attached {
			t.Errorf("%s: attached to the ready row = %v, want %v", tc.name, attached, tc.attached)
		}
		var stored string
		if len(st.upserted) == 1 {
			stored = st.upserted[0].Image
		}
		if stored != tc.stored || len(st.upserted) > 1 {
			t.Errorf("%s: upserted %+v, want a row for %q", tc.name, st.upserted, tc.stored)
		}
	}
}
