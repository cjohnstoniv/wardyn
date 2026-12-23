// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// childTreeStore serves a small tree of runs by id. The child under kill is the embedded dispatch store's run, so
// the kill's state claim lands on it; every other run is read from others.
type childTreeStore struct {
	*dispatchTestStore
	others map[uuid.UUID]types.AgentRun
	getErr error
}

func (s *childTreeStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	if s.getErr != nil && id != s.run.ID && s.others[id].ID == uuid.Nil {
		return types.AgentRun{}, s.getErr
	}
	if id == s.run.ID {
		return s.dispatchTestStore.GetRun(ctx, id)
	}
	if r, ok := s.others[id]; ok {
		return r, nil
	}
	return types.AgentRun{}, store.ErrNotFound
}

// childTree is a parent and its child, plus a grandchild and the grandchild's sibling, behind one server: the sibling
// is in the parent's tree but is the child's child, not the parent's.
type childTree struct {
	srv                           *Server
	st                            *childTreeStore
	audit                         *syncAudit
	parent, child, grand, sibling uuid.UUID
	parentTok, spiffe             string
}

func newChildTree(t *testing.T, childState types.RunState) *childTree {
	t.Helper()
	h := newHarness(t)
	ct := &childTree{parent: uuid.New(), child: uuid.New(), grand: uuid.New(), sibling: uuid.New(), audit: &syncAudit{}}
	root := ct.parent
	ds := &dispatchTestStore{
		run:   types.AgentRun{ID: ct.child, CreatedBy: "t@example.com", SandboxRef: "sbx-1", ParentRunID: &ct.parent, RootRunID: &root, ChildDepth: 1},
		state: childState,
	}
	ct.st = &childTreeStore{dispatchTestStore: ds, others: map[uuid.UUID]types.AgentRun{
		ct.parent:  {ID: ct.parent, State: types.RunRunning, CreatedBy: "t@example.com", RootRunID: &root},
		ct.grand:   {ID: ct.grand, State: types.RunRunning, CreatedBy: "t@example.com", ParentRunID: &ct.child, RootRunID: &root, ChildDepth: 2},
		ct.sibling: {ID: ct.sibling, State: types.RunRunning, CreatedBy: "t@example.com", ParentRunID: &ct.child, RootRunID: &root, ChildDepth: 2},
	}}
	cfg := baseTestConfig(h, ct.st)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Audit = ct.audit
	ct.srv = New(cfg)
	ct.parentTok = h.mintRunToken(t, ct.parent)
	claims, err := h.idp.Verify(context.Background(), ct.parentTok, internalAudience)
	if err != nil {
		t.Fatalf("verify the parent's token: %v", err)
	}
	ct.spiffe = claims.SPIFFEID
	return ct
}

func (ct *childTree) get(t *testing.T, tok string, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, ct.srv, http.MethodGet, "/api/v1/internal/runs/children/"+id.String(), tok, "")
}

func (ct *childTree) kill(t *testing.T, tok string, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, ct.srv, http.MethodPost, "/api/v1/internal/runs/children/"+id.String()+"/kill", tok, "")
}

func TestChildRunStatusOnlyOwnChildren(t *testing.T) {
	ct := newChildTree(t, types.RunRunning)
	w := ct.get(t, ct.parentTok, ct.child)
	if w.Code != http.StatusOK {
		t.Fatalf("the parent reading its child = %d %s, want 200", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != ct.child.String() || got["state"] != string(types.RunRunning) || len(got) != 2 {
		t.Errorf("status = %v, want only the id and the state of a running child", got)
	}
	for name, id := range map[string]uuid.UUID{"a grandchild": ct.grand, "a sibling": ct.sibling, "its own parent": ct.parent, "a missing run": uuid.New()} {
		w := ct.get(t, ct.parentTok, id)
		if w.Code != http.StatusNotFound || errorReason(w) != "child_run_not_found" {
			t.Errorf("reading %s = %d %s, want 404 child_run_not_found", name, w.Code, w.Body.String())
		}
	}
}

func TestChildRunKillByParent(t *testing.T) {
	ct := newChildTree(t, types.RunRunning)
	w := ct.kill(t, ct.parentTok, ct.child)
	if w.Code != http.StatusAccepted {
		t.Fatalf("kill = %d %s, want 202", w.Code, w.Body.String())
	}
	if got := ct.st.State(); got != types.RunKilled {
		t.Errorf("child state = %s, want KILLED", got)
	}
	rows := ct.audit.eventsFor(ct.child, "run.kill")
	if len(rows) != 1 || rows[0].ActorType != types.ActorAgent || rows[0].Actor != ct.spiffe {
		t.Errorf("run.kill rows = %+v, want one by the agent actor %q", rows, ct.spiffe)
	}
}

func TestChildRunKillRefusedForNonChild(t *testing.T) {
	ct := newChildTree(t, types.RunRunning)
	for name, id := range map[string]uuid.UUID{"a grandchild": ct.grand, "a sibling": ct.sibling, "its own parent": ct.parent} {
		w := ct.kill(t, ct.parentTok, id)
		if w.Code != http.StatusNotFound || errorReason(w) != "child_run_not_found" {
			t.Errorf("killing %s = %d %s, want 404 child_run_not_found", name, w.Code, w.Body.String())
		}
	}
	if got := ct.st.State(); got != types.RunRunning {
		t.Errorf("the child state = %s after refused kills, want RUNNING", got)
	}
	if rows := ct.audit.snapshot(); len(rows) != 0 {
		for _, r := range rows {
			if r.Action == "run.kill" {
				t.Errorf("a refused kill wrote %+v", r)
			}
		}
	}
}

func TestChildRunKillRefusesFinishedChild(t *testing.T) {
	ct := newChildTree(t, types.RunCompleted)
	code := 0
	ct.st.run.ExitCode = &code
	w := ct.kill(t, ct.parentTok, ct.child)
	if w.Code != http.StatusConflict || errorReason(w) != reasonRunKillAlreadyTerminal {
		t.Fatalf("kill of a completed child = %d %s, want 409 %s", w.Code, w.Body.String(), reasonRunKillAlreadyTerminal)
	}
	if got := ct.st.State(); got != types.RunCompleted {
		t.Errorf("child state = %s, want COMPLETED unchanged", got)
	}
	run, err := ct.st.GetRun(context.Background(), ct.child)
	if err != nil || run.ExitCode == nil || *run.ExitCode != 0 {
		t.Errorf("child exit code = %v (err %v), want 0 unchanged", run.ExitCode, err)
	}
}

func TestChildRunStatusReadError(t *testing.T) {
	ct := newChildTree(t, types.RunRunning)
	ct.st.getErr = errors.New("store down")
	other := uuid.New()
	for name, w := range map[string]*httptest.ResponseRecorder{"status": ct.get(t, ct.parentTok, other), "kill": ct.kill(t, ct.parentTok, other)} {
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s with a failing read = %d %s, want 500, not 404", name, w.Code, w.Body.String())
		}
	}
}
