// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// beforeEndStore runs a hook ahead of each session end, to attach a run the way a concurrent confirmation does.
type beforeEndStore struct {
	*startOrderStore
	beforeEnd func(id uuid.UUID)
}

func (s *beforeEndStore) EndAssistantSession(ctx context.Context, id uuid.UUID, reason string) (bool, *uuid.UUID, error) {
	if s.beforeEnd != nil {
		s.beforeEnd(id)
	}
	return s.startOrderStore.EndAssistantSession(ctx, id, reason)
}

// A confirmation that replaces the draft (the serving binding changed) stops the run another confirmation attached
// to the replaced row, and its own session stays live.
func TestAssistantConfirmReplaceStopsTheRunAttachedMeanwhile(t *testing.T) {
	e := newStartOrderEnv(t)
	created, _ := e.created(t)
	e.f.site.Assistant.Providers = e.f.site.Assistant.Providers[1:]
	digest := e.buildFilesEnv.digest(t)
	var attached uuid.UUID
	e.so.beforeReplace = func(old uuid.UUID) {
		attached = e.f.seedRun(t, e.person)
		if err := e.f.AttachAssistantRun(context.Background(), old, attached); err != nil {
			t.Error(err)
		}
	}
	w := e.confirm(t, e.cookie, created.ID, digest)
	var out assistantBuildFilesConfirmView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == created.ID {
		t.Fatalf("confirm = %d %s, want 200 on a new session", w.Code, w.Body)
	}
	if attached == uuid.Nil {
		t.Fatal("no run was attached ahead of the replace")
	}
	if got := e.f.runState(t, attached); !got.IsTerminal() {
		t.Errorf("the run attached to the replaced row = %s, want stopped", got)
	}
	if got := e.f.session(out.ID); !got.Live() || got.RunID == nil || e.f.runState(t, *got.RunID).IsTerminal() {
		t.Errorf("the new session = %s with run %v, want live on a live run", got.State, got.RunID)
	}
}

// A confirm-side end of a fetching row stops the run another confirmation attached between the read and the end:
// when the held files cannot be read back, and when the workspace is no longer the person's to use.
func TestAssistantConfirmEndsStopTheRunAttachedMeanwhile(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		breakIt      func(e *startOrderEnv, id uuid.UUID)
	}{
		{"unreadable held files", types.AssistantEndIdle, func(e *startOrderEnv, id uuid.UUID) {
			e.f.amu.Lock()
			defer e.f.amu.Unlock()
			s := e.f.sessions[id]
			s.Draft = []byte("not json")
			e.f.sessions[id] = s
		}},
		{"workspace gone", types.AssistantEndTurnedOff, func(e *startOrderEnv, _ uuid.UUID) { delete(e.st.ws, e.ws.ID) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newStartOrderEnv(t)
			created, digest := e.created(t)
			var attached uuid.UUID
			e.srv.cfg.Store = &beforeEndStore{startOrderStore: e.so, beforeEnd: func(id uuid.UUID) {
				attached = e.f.seedRun(t, e.person)
				if err := e.f.AttachAssistantRun(context.Background(), id, attached); err != nil {
					t.Error(err)
				}
			}}
			c.breakIt(e, created.ID)
			e.confirm(t, e.cookie, created.ID, digest)
			if attached == uuid.Nil {
				t.Fatal("no run was attached ahead of the end")
			}
			if got := e.f.session(created.ID); got.Live() || got.EndReason != c.reason {
				t.Errorf("the session = %s/%s, want ended as %s", got.State, got.EndReason, c.reason)
			}
			if got := e.f.runState(t, attached); !got.IsTerminal() {
				t.Errorf("the run attached ahead of the end = %s, want stopped", got)
			}
		})
	}
}

// afterDraftStore runs a hook once the held files are stored, as a confirmation from another tab can from then on.
type afterDraftStore struct {
	*startOrderStore
	afterDraft func(id uuid.UUID)
}

func (s *afterDraftStore) SetAssistantDraft(ctx context.Context, id uuid.UUID, draft []byte) error {
	err := s.startOrderStore.SetAssistantDraft(ctx, id, draft)
	if err == nil && draft != nil && s.afterDraft != nil {
		s.afterDraft(id)
	}
	return err
}

// A repository draft's startup that fails after another tab confirmed the visible session ends it and stops the run
// that confirmation attached, rather than leaving the run without a session.
func TestAssistantRepoDraftStartupFailureStopsAnAttachedRun(t *testing.T) {
	e := newStartOrderEnv(t)
	var attached, session uuid.UUID
	e.srv.cfg.Store = &afterDraftStore{startOrderStore: e.so, afterDraft: func(id uuid.UUID) {
		session, attached = id, e.f.seedRun(t, e.person)
		if err := e.f.AttachAssistantRun(context.Background(), id, attached); err != nil {
			t.Error(err)
		}
	}}
	e.f.appendFail = types.AssistantEventState
	if w := e.create(t, e.digest, ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("create = %d %s, want 500", w.Code, w.Body)
	}
	if attached == uuid.Nil {
		t.Fatal("no run was attached after the held files were stored")
	}
	if got := e.f.session(session); got.Live() || got.EndReason != types.AssistantEndProviderError {
		t.Errorf("the session = %s/%s, want ended as a provider error", got.State, got.EndReason)
	}
	if got := e.f.runState(t, attached); !got.IsTerminal() {
		t.Errorf("the run attached after the draft was stored = %s, want stopped", got)
	}
}
