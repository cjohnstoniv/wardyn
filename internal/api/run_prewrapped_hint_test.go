// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// prewrapHintStore answers GetBaseImageByRef from its one row, or with err.
type prewrapHintStore struct {
	store.Store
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

// With no image builder, a digest no prewrapped row names keeps the builder reason and text and adds the
// way to register it, but only where this control plane can check a prewrapped image. A row that is not
// ready, a store that cannot be read, a tag, and a substrate that checks nothing keep today's answers. The
// workspace door's refusal carries the same hint.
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
		{"a tag", "ghcr.io/acme/agent:1", checker, nil, reasonImageBuilderUnavailable, false},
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
		hint := fmt.Sprintf(prewrappedRegisterHint, tc.image)
		if strings.HasSuffix(msg, hint) != tc.hint {
			t.Errorf("%s: hint given = %v, want %v: %s", tc.name, !tc.hint, tc.hint, msg)
		}
		if reason != reasonImageBuilderUnavailable {
			continue
		}
		if !strings.Contains(msg, "no image builder wired") {
			t.Errorf("%s: the builder text is gone: %s", tc.name, msg)
		}
		ws := workspaceNoBuilderMsg(msg, tc.image)
		if want := fmt.Sprintf(workspaceBaseImageNoBuilderMsg, tc.image); !strings.HasPrefix(ws, want) || strings.HasSuffix(ws, hint) != tc.hint {
			t.Errorf("%s: workspace refusal %q", tc.name, ws)
		}
		if !tc.hint && ws != fmt.Sprintf(workspaceBaseImageNoBuilderMsg, tc.image) {
			t.Errorf("%s: workspace refusal changed: %q", tc.name, ws)
		}
	}
	h := newHarness(t)
	cfg := baseTestConfig(h, &prewrapHintStore{})
	cfg.Runner = checker
	msg, _ := New(cfg).validateImageBuildRequest(context.Background(), createRunRequest{Image: unregistered})
	if want := "a custom sandbox image was requested but this control plane has no image builder wired " +
		"(start wardynd with -tags docker and set WARDYN_ENVBUILD_TOOLS_DIR / -envbuild). Image " + unregistered +
		" is pinned by digest but is not registered as a prewrapped base image: if it is built FROM agent-base, register it " +
		"(POST /api/v1/base-images with kind \"prewrapped\", or Images in the console), then retry the run once the image passes its check."; msg != want {
		t.Errorf("refusal =\n%s\nwant\n%s", msg, want)
	}
}
