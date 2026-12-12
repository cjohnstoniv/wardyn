// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// deleteAfterReadStore runs one write right after the handler's first read of the workspace: another request's
// change committing between the handler's read and its delete, made deterministic (the racingStore shape).
type deleteAfterReadStore struct {
	PG        store.PG
	once      sync.Once
	afterRead func()
}

func (s *deleteAfterReadStore) GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error) {
	ws, err := s.PG.GetWorkspace(ctx, id)
	if s.afterRead != nil {
		s.once.Do(s.afterRead)
	}
	return ws, err
}

// TestPG_WorkspaceDelete_RefusesAChangeBetweenReadAndDelete runs DELETE /workspaces/{id} over a real Postgres
// with an owner change or a run claim landing between the handler's read and the delete: the delete refuses and
// the row stays, where the old keyed-by-id delete removed it.
func TestPG_WorkspaceDelete_RefusesAChangeBetweenReadAndDelete(t *testing.T) {
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	ctx := context.Background()
	memberA := ssoSession(t, "sub-member-a", "a@corp.example", oidc.RoleUser)
	admin := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)

	for _, c := range []struct {
		name       string
		who        *http.Cookie
		change     func(id, runID uuid.UUID) error
		wantCode   int
		wantReason string
		wantOwner  string
		wantRun    bool
		wantGone   bool
	}{
		{
			name: "handed to another member", who: memberA,
			change: func(id, _ uuid.UUID) error {
				_, err := pg.SetWorkspaceOwner(ctx, id, "sub-member-b")
				return err
			},
			wantCode: http.StatusNotFound, wantReason: "workspace_not_found", wantOwner: "sub-member-b",
		},
		{
			name: "reassigned to the operator", who: memberA,
			change: func(id, _ uuid.UUID) error {
				_, err := pg.SetWorkspaceOwner(ctx, id, "")
				return err
			},
			wantCode: http.StatusForbidden, wantReason: "admin_surface", wantOwner: "",
		},
		{
			name: "a recording claimed", who: admin,
			change: func(id, runID uuid.UUID) error {
				_, applied, err := pg.ClaimWorkspaceActiveRun(ctx, id, runID, nil)
				if err == nil && !applied {
					err = errors.New("the claim was not applied")
				}
				return err
			},
			wantCode: http.StatusConflict, wantReason: "workspace_delete_active_run", wantOwner: "sub-member-a", wantRun: true,
		},
		{
			name: "nothing changed", who: memberA,
			change:   func(uuid.UUID, uuid.UUID) error { return nil },
			wantCode: http.StatusNoContent, wantGone: true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			rs := &deleteAfterReadStore{PG: pg}
			h := newHarness(t)
			h.srv.cfg.Store = overPG(rs)
			h.srv.cfg.OIDC = &oidc.Authenticator{}
			h.srv.router = h.srv.routes()

			now := time.Now().UTC()
			ws, err := pg.CreateWorkspace(ctx, types.Workspace{
				ID: uuid.New(), Name: "ws-del-" + uuid.NewString(), OwnedBy: "sub-member-a", Status: types.WorkspaceScanned,
				Sources:   []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
				CreatedAt: now, UpdatedAt: now,
			})
			if err != nil {
				t.Fatalf("create workspace: %v", err)
			}
			t.Cleanup(func() {
				_, _ = pg.DeleteWorkspace(context.Background(), ws.ID, func(types.Workspace) error { return nil })
			})
			runID := uuid.New()
			rs.afterRead = func() {
				if err := c.change(ws.ID, runID); err != nil {
					t.Errorf("the change after the read: %v", err)
				}
			}

			w := doSSO(t, h.srv, http.MethodDelete, "/api/v1/workspaces/"+ws.ID.String(), c.who, "")
			if w.Code != c.wantCode {
				t.Fatalf("code = %d, want %d; body=%s", w.Code, c.wantCode, w.Body.String())
			}
			if c.wantReason != "" && wireReason(t, w) != c.wantReason {
				t.Errorf("reason = %q, want %q; body=%s", wireReason(t, w), c.wantReason, w.Body.String())
			}
			if c.wantRun && !strings.Contains(w.Body.String(), runID.String()) {
				t.Errorf("the 409 does not name the run %s: %s", runID, w.Body.String())
			}
			got, err := pg.GetWorkspace(ctx, ws.ID)
			if c.wantGone {
				if !errors.Is(err, store.ErrNotFound) {
					t.Errorf("after the delete: %v, want ErrNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the refused delete left no row: %v", err)
			}
			if got.OwnedBy != c.wantOwner {
				t.Errorf("owner = %q, want %q", got.OwnedBy, c.wantOwner)
			}
			if c.wantRun && (got.ActiveRunID == nil || *got.ActiveRunID != runID) {
				t.Errorf("active run = %v, want %s", got.ActiveRunID, runID)
			}
		})
	}
}
