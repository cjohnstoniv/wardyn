// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// deleteRecheckStore is an ownerStore whose row changes right after the handler's first read, so the handler
// decides on the old row and only the delete's own check sees the new one. DeleteWorkspace judges the current
// row the way the real store does.
type deleteRecheckStore struct {
	*ownerStore
	once      sync.Once
	afterRead func(*ownerStore)
	deleted   bool
}

func (s *deleteRecheckStore) GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error) {
	ws, err := s.ownerStore.GetWorkspace(ctx, id)
	if s.afterRead != nil {
		s.once.Do(func() { s.afterRead(s.ownerStore) })
	}
	return ws, err
}

func (s *deleteRecheckStore) DeleteWorkspace(ctx context.Context, id uuid.UUID, check func(types.Workspace) error) (types.Workspace, error) {
	if check == nil {
		return types.Workspace{}, store.ErrWorkspaceDeleteUnchecked
	}
	cur, err := s.ownerStore.GetWorkspace(ctx, id)
	if err != nil {
		return types.Workspace{}, err
	}
	if err := check(cur); err != nil {
		return cur, err
	}
	s.deleted = true
	return cur, nil
}

// deleteRecheckEnv is one server over a deleteRecheckStore holding a member-owned workspace with a built image.
type deleteRecheckEnv struct {
	srv    *Server
	st     *deleteRecheckStore
	h      *harness
	rr     *imageRemoverRunner
	id     uuid.UUID
	member *http.Cookie
	admin  *http.Cookie
}

func newDeleteRecheckEnv(t *testing.T) *deleteRecheckEnv {
	t.Helper()
	st := &deleteRecheckStore{ownerStore: newOwnerStore()}
	h := newHarness(t)
	cfg := baseTestConfig(h, st)
	cfg.OIDC = &oidc.Authenticator{}
	rr := &imageRemoverRunner{fakeRunner: &fakeRunner{}}
	cfg.Runner = rr
	id := uuid.New()
	st.put(types.Workspace{ID: id, OwnedBy: ownerMemberSub, ImageRef: "wardyn/ws:read"})
	return &deleteRecheckEnv{
		srv: New(cfg), st: st, h: h, rr: rr, id: id,
		member: ssoSession(t, ownerMemberSub, "member@corp.example", oidc.RoleUser),
		admin:  ssoSession(t, "sub-owner-admin", "admin@corp.example", oidc.RoleAdmin),
	}
}

// changeAfterRead makes the row the given copy of the one the handler read, right after that read.
func (e *deleteRecheckEnv) changeAfterRead(change func(ws *types.Workspace)) {
	e.st.afterRead = func(o *ownerStore) {
		ws, _ := o.GetWorkspace(context.Background(), e.id)
		change(&ws)
		o.put(ws)
	}
}

func (e *deleteRecheckEnv) removed() []string {
	e.rr.mu.Lock()
	defer e.rr.mu.Unlock()
	return append([]string(nil), e.rr.removed...)
}

func (e *deleteRecheckEnv) auditCount(action, target string) int {
	n := 0
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == action && (target == "" || ev.Target == target) {
			n++
		}
	}
	return n
}

// TestWorkspaceDelete_OwnerChangedAfterTheReadIsRefused: the owner check ran on a read that is already stale
// when the delete starts, so it must run again on the row the delete locks.
func TestWorkspaceDelete_OwnerChangedAfterTheReadIsRefused(t *testing.T) {
	for _, c := range []struct {
		name       string
		owner      string
		wantCode   int
		wantReason string
		wantDenied bool
	}{
		{"handed to another member", "sub-other-member", http.StatusNotFound, "workspace_not_found", true},
		{"reassigned to the operator", "", http.StatusForbidden, "admin_surface", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newDeleteRecheckEnv(t)
			e.changeAfterRead(func(ws *types.Workspace) { ws.OwnedBy = c.owner })
			w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/workspaces/"+e.id.String(), e.member, "")
			if w.Code != c.wantCode || wireReason(t, w) != c.wantReason {
				t.Fatalf("code = %d reason = %q, want %d %q; body=%s", w.Code, wireReason(t, w), c.wantCode, c.wantReason, w.Body.String())
			}
			if c.wantDenied && e.auditCount("authz.denied", e.id.String()) == 0 {
				t.Error("no authz.denied audit for the refused delete")
			}
			if n := e.auditCount("workspace.delete", ""); n != 0 {
				t.Errorf("workspace.delete events = %d, want 0", n)
			}
			if e.st.deleted {
				t.Error("the workspace was deleted")
			}
			if got := e.removed(); len(got) != 0 {
				t.Errorf("ImageRemove calls = %v, want none", got)
			}
		})
	}
}

// TestWorkspaceDelete_RecordingClaimedAfterTheReadIsRefused: a run that claims the workspace after the read
// still stops the delete.
func TestWorkspaceDelete_RecordingClaimedAfterTheReadIsRefused(t *testing.T) {
	e := newDeleteRecheckEnv(t)
	runID := uuid.New()
	e.changeAfterRead(func(ws *types.Workspace) { ws.ActiveRunID = &runID })
	w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/workspaces/"+e.id.String(), e.admin, "")
	if w.Code != http.StatusConflict || wireReason(t, w) != "workspace_delete_active_run" || !strings.Contains(w.Body.String(), runID.String()) {
		t.Fatalf("code = %d reason = %q body=%s, want 409 workspace_delete_active_run naming %s", w.Code, wireReason(t, w), w.Body.String(), runID)
	}
	if e.st.deleted {
		t.Error("the workspace was deleted")
	}
	if got := e.removed(); len(got) != 0 {
		t.Errorf("ImageRemove calls = %v, want none", got)
	}
}

// TestWorkspaceDelete_ForeignAndInUseAnswersAsForeign: a row that is no longer the caller's answers as foreign
// even while a run holds it, so the in-use answer cannot be used to probe another member's workspace.
func TestWorkspaceDelete_ForeignAndInUseAnswersAsForeign(t *testing.T) {
	e := newDeleteRecheckEnv(t)
	runID := uuid.New()
	e.changeAfterRead(func(ws *types.Workspace) { ws.OwnedBy, ws.ActiveRunID = "sub-other-member", &runID })
	w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/workspaces/"+e.id.String(), e.member, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), runID.String()) {
		t.Errorf("the 404 names the run: %s", w.Body.String())
	}
	if e.st.deleted {
		t.Error("the workspace was deleted")
	}
}

// TestWorkspaceDelete_CleanupAndAuditUseTheDeletedRow: the image that is reclaimed and the owner the audit row
// names come from the row the delete removed, not from the read before it.
func TestWorkspaceDelete_CleanupAndAuditUseTheDeletedRow(t *testing.T) {
	e := newDeleteRecheckEnv(t)
	e.changeAfterRead(func(ws *types.Workspace) { ws.OwnedBy, ws.ImageRef = "sub-other-member", "wardyn/ws:deleted" })
	w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/workspaces/"+e.id.String(), e.admin, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("code = %d, want 204; body=%s", w.Code, w.Body.String())
	}
	if !e.st.deleted {
		t.Error("the workspace was not deleted")
	}
	if got := e.removed(); !slices.Equal(got, []string{"wardyn/ws:deleted"}) {
		t.Errorf("ImageRemove calls = %v, want exactly [wardyn/ws:deleted]", got)
	}
	var rows []types.AuditEvent
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == "workspace.delete" {
			rows = append(rows, ev)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("workspace.delete events = %d, want 1", len(rows))
	}
	if got, _ := auditDataField(t, rows[0], "workspace_owner"); got != "sub-other-member" {
		t.Errorf("workspace_owner = %q, want sub-other-member", got)
	}
}
