// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"errors"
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

// unreadablePrewrappedStore fails every prewrapped row lookup.
type unreadablePrewrappedStore struct{ *hintPinStore }

func (unreadablePrewrappedStore) GetBaseImageByRef(context.Context, string, string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, errors.New("connection reset")
}

var _ store.Store = unreadablePrewrappedStore{}

// savedImageRefs are the references a workspace saved in these tests: neither may reach a member's run hint or its
// run.build rows, though the log keeps the builder's text.
const (
	savedTagRef    = "ghcr.io/acme/saved-base:1"
	savedPrewrapRe = "ghcr.io/acme/saved-prewrapped@sha256:"
)

// TestCreateRun_SavedImageFailureNamesNoReference: a launch whose image a workspace saved fails with a hint and
// run.build rows that name the saved base image, not the reference, whichever door chose it and wherever it failed:
// the wrap, the builder missing, a prewrapped row not ready, missing or unreadable. An image the caller named stays
// named.
func TestCreateRun_SavedImageFailureNamesNoReference(t *testing.T) {
	prewrap := savedPrewrapRe + strings.Repeat("ab", 32)
	savedTag := types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: "custom", Image: savedTagRef}}
	savedPW := types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: types.BaseImageKindPrewrapped, Image: prewrap}}
	for _, tc := range []struct {
		name      string
		req       createRunRequest
		ws        types.Workspace
		noBuilder bool
		lookup    string // the prewrapped row lookup's answer: "" none (no row), "not ready" or "unreadable"
		hide      string // the reference no hint or row may carry
		want      string // the hint must carry it
	}{
		{"policy-carried workspace image, wrap fails", createRunRequest{Agent: "claude-code"}, savedTag, false, "", savedTagRef, "saved base image"},
		{"workspace image seeded into the request, wrap fails", createRunRequest{Agent: "claude-code", Image: savedTagRef}, savedTag, false, "", savedTagRef, "saved base image"},
		{"policy-carried workspace image, no builder", createRunRequest{Agent: "claude-code"}, savedTag, true, "", savedTagRef, "chosen base image"},
		{"policy-carried prewrapped image, not ready", createRunRequest{Agent: "claude-code"}, savedPW, false, "not ready", prewrap, "saved base image"},
		{"policy-carried prewrapped image, no row", createRunRequest{Agent: "claude-code"}, savedPW, false, "", prewrap, "saved base image"},
		{"policy-carried prewrapped image, unreadable row", createRunRequest{Agent: "claude-code"}, savedPW, false, "unreadable", prewrap, "saved base image"},
		{"seeded prewrapped image, not ready", createRunRequest{Agent: "claude-code", Image: prewrap}, savedPW, false, "not ready", prewrap, "saved base image"},
		{"caller's own image, wrap fails", createRunRequest{Agent: "claude-code", Image: "ghcr.io/acme/mine:2"}, savedTag, false, "", "", "ghcr.io/acme/base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSlog(t)
			h := newHarness(t)
			hs := &hintPinStore{pinStore: &pinStore{createDetachStore: newCreateDetachStore()}}
			var st store.Store = hs
			switch tc.lookup {
			case "not ready":
				st = notReadyPrewrappedStore{hs}
			case "unreadable":
				st = unreadablePrewrappedStore{hs}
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
			row := string(waitForRecAudit(t, h.audit, run.ID, "run.build", "failure").Data)
			if !strings.Contains(hint, tc.want) && !strings.Contains(row, tc.want) {
				t.Errorf("hint %q and row %s, want one to name %q", hint, row, tc.want)
			}
			if tc.hide != "" && (strings.Contains(hint, tc.hide) || strings.Contains(row, tc.hide)) {
				t.Errorf("hint %q and row %s carry the saved reference %s", hint, row, tc.hide)
			}
			if tc.hide == "" && (!strings.Contains(hint, "pull access denied for ghcr.io/acme/base") || !strings.Contains(row, "ghcr.io/acme/mine:2")) {
				t.Errorf("hint %q and row %s, want the caller's image and the builder's answer kept", hint, row)
			}
			if tc.hide != "" && !tc.noBuilder && tc.ws.BaseImage.Kind != types.BaseImageKindPrewrapped && !strings.Contains(logs.String(), "pull access denied for ghcr.io/acme/base") {
				t.Errorf("log %q lost the builder's error", logs.String())
			}
		})
	}
}

// TestCreateRun_SavedImageSuccessNamesNoReference: a launch whose image a workspace saved wraps it, and its run.build
// success row names the saved base image as its failure rows do, never the reference, while the build and the
// workspace's stored record keep the reference itself. An image the caller named stays named.
func TestCreateRun_SavedImageSuccessNamesNoReference(t *testing.T) {
	savedTag := types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: "custom", Image: savedTagRef}}
	for _, tc := range []struct {
		name string
		req  createRunRequest
		hide string // the reference the row may not carry
		want string // the row must carry it
	}{
		{"policy-carried workspace image", createRunRequest{Agent: "claude-code"}, savedTagRef, workspaceSavedImage},
		{"workspace image seeded into the request", createRunRequest{Agent: "claude-code", Image: savedTagRef}, savedTagRef, workspaceSavedImage},
		{"caller's own image", createRunRequest{Agent: "claude-code", Image: "ghcr.io/acme/mine:2"}, "", "ghcr.io/acme/mine:2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			st := &pinStore{createDetachStore: newCreateDetachStore()}
			b := &pinRecordingBuilder{}
			cfg := baseTestConfig(h, st)
			cfg.ImageBuilder = b
			run := newFinalizeRun()
			run.State = types.RunPending
			if _, err := st.CreateRun(t.Context(), run); err != nil {
				t.Fatal(err)
			}
			if _, _, failed := New(cfg).resolveCreateRunImage(t.Context(), tc.req, run, []types.Workspace{savedTag}); failed {
				t.Fatal("the run failed")
			}
			row := string(waitForRecAudit(t, h.audit, run.ID, "run.build", "success").Data)
			if !strings.Contains(row, tc.want) || (tc.hide != "" && strings.Contains(row, tc.hide)) {
				t.Errorf("success row %s, want it to name %q and not %q", row, tc.want, tc.hide)
			}
			if got := b.wrapped(); len(got) != 1 || got[0] != cmp.Or(tc.req.Image, savedTagRef) {
				t.Errorf("FinalizeBase bases = %q, want the reference itself", got)
			}
			st.wsMu.Lock()
			rec := st.wsRecord
			st.wsMu.Unlock()
			if tc.req.Image == "" && (rec == nil || rec.Inputs.Base.Ref != savedTagRef || !strings.Contains(row, `"record_sha256"`)) {
				t.Errorf("stored record %+v and row %s, want the record to keep the reference and the row its digest", rec, row)
			}
		})
	}
}
