// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// notReadyPrewrappedStore answers every digest-pinned ref with a prewrapped row that has not passed its check.
type notReadyPrewrappedStore struct{ *hintPinStore }

func (notReadyPrewrappedStore) GetBaseImageByRef(_ context.Context, kind, ref string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{Kind: kind, Image: ref, Check: &types.BaseImageCheck{Status: "failed"}}, nil
}

var _ store.Store = notReadyPrewrappedStore{}

// savedImageRefs are the references a workspace saved in these tests: neither may reach a member's run hint or its
// run.build rows, though the log keeps the builder's text.
const (
	savedTagRef    = "ghcr.io/acme/saved-base:1"
	savedPrewrapRe = "ghcr.io/acme/saved-prewrapped@sha256:"
)

// TestCreateRun_SavedImageFailureNamesNoReference: a launch whose image a workspace saved fails with a hint and
// run.build rows that name the saved base image, not the reference, whichever door chose it and wherever it failed:
// the wrap, the builder missing, a prewrapped image not ready. An image the caller named stays named.
func TestCreateRun_SavedImageFailureNamesNoReference(t *testing.T) {
	prewrap := savedPrewrapRe + strings.Repeat("ab", 32)
	savedTag := types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: "custom", Image: savedTagRef}}
	savedPW := types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: types.BaseImageKindPrewrapped, Image: prewrap}}
	for _, tc := range []struct {
		name      string
		req       createRunRequest
		ws        types.Workspace
		noBuilder bool
		notReady  bool
		noRow     bool   // the failure is the hint's alone: the prewrapped lane writes no run.build row
		hide      string // the reference no hint or row may carry
		want      string // the hint must carry it
	}{
		{"policy-carried workspace image, wrap fails", createRunRequest{Agent: "claude-code"}, savedTag, false, false, false, savedTagRef, "saved base image"},
		{"workspace image seeded into the request, wrap fails", createRunRequest{Agent: "claude-code", Image: savedTagRef}, savedTag, false, false, false, savedTagRef, "saved base image"},
		{"policy-carried workspace image, no builder", createRunRequest{Agent: "claude-code"}, savedTag, true, false, false, savedTagRef, "chosen base image"},
		{"policy-carried prewrapped image, not ready", createRunRequest{Agent: "claude-code"}, savedPW, false, true, true, prewrap, "saved base image"},
		{"seeded prewrapped image, not ready", createRunRequest{Agent: "claude-code", Image: prewrap}, savedPW, false, true, false, prewrap, "saved base image"},
		{"caller's own image, wrap fails", createRunRequest{Agent: "claude-code", Image: "ghcr.io/acme/mine:2"}, savedTag, false, false, false, "", "ghcr.io/acme/base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSlog(t)
			h := newHarness(t)
			hs := &hintPinStore{pinStore: &pinStore{createDetachStore: newCreateDetachStore()}}
			var st store.Store = hs
			if tc.notReady {
				st = notReadyPrewrappedStore{hs}
			}
			cfg := baseTestConfig(h, st)
			if !tc.noBuilder {
				cfg.ImageBuilder = failingWrapBuilder{}
			}
			run := newFinalizeRun()
			run.State = types.RunPending
			if _, err := st.CreateRun(t.Context(), run); err != nil {
				t.Fatal(err)
			}
			srv := New(cfg)
			if _, _, failed := srv.resolveCreateRunImage(t.Context(), tc.req, run, []types.Workspace{tc.ws}); !failed {
				t.Fatal("the run launched")
			}
			hs.wsMu.Lock()
			hint := hs.hint
			hs.wsMu.Unlock()
			var row string
			if !tc.noRow {
				row = string(waitForRecAudit(t, h.audit, run.ID, "run.build", "failure").Data)
			}
			if !strings.Contains(hint, tc.want) && !strings.Contains(row, tc.want) {
				t.Errorf("hint %q and row %s, want one to name %q", hint, row, tc.want)
			}
			if tc.hide != "" && (strings.Contains(hint, tc.hide) || strings.Contains(row, tc.hide)) {
				t.Errorf("hint %q and row %s carry the saved reference %s", hint, row, tc.hide)
			}
			if tc.hide == "" && (!strings.Contains(hint, "pull access denied for ghcr.io/acme/base") || !strings.Contains(row, "ghcr.io/acme/mine:2")) {
				t.Errorf("hint %q and row %s, want the caller's image and the builder's answer kept", hint, row)
			}
			if tc.hide != "" && !tc.noBuilder && !tc.notReady && !strings.Contains(logs.String(), "pull access denied for ghcr.io/acme/base") {
				t.Errorf("log %q lost the builder's error", logs.String())
			}
		})
	}
}
