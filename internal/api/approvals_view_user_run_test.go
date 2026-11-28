// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestApprovalsList_ViewUserWithRunIDListsOnlyOwnRun: view=user is the caller's own runs, with run_id as without
// it. An administrator naming another person's run gets an empty page, their own run lists its rows, and
// without view the other run's rows are listed as before.
func TestApprovalsList_ViewUserWithRunIDListsOnlyOwnRun(t *testing.T) {
	const adminSub = "sub-view-run-admin"
	srv, ast, aap, _ := newAuthzMatrixServer(t)
	seedRunOwnedBy := func(createdBy string) uuid.UUID {
		id := uuid.New()
		ast.mu.Lock()
		ast.runs[id] = types.AgentRun{ID: id, CreatedBy: createdBy, State: types.RunRunning, Agent: "claude-code"}
		ast.mu.Unlock()
		return id
	}
	mineRun, foreignRun := seedRunOwnedBy(adminSub), seedRunOwnedBy("sub-view-run-someone-else")
	mineAP, foreignAP := aap.seed(mineRun), aap.seed(foreignRun)
	admin := ssoSession(t, adminSub, "view-run-admin@corp.example", oidc.RoleAdmin)

	list := func(query string) []types.ApprovalRequest {
		t.Helper()
		w := doSSO(t, srv, http.MethodGet, "/api/v1/approvals?"+query, admin, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: code = %d; body=%s", query, w.Code, w.Body)
		}
		var rows []types.ApprovalRequest
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatalf("%s: decode: %v", query, err)
		}
		return rows
	}
	if rows := list("view=user&run_id=" + foreignRun.String()); len(rows) != 0 {
		t.Errorf("view=user on another person's run listed %d row(s), want none", len(rows))
	}
	if rows := list("view=user&run_id=" + mineRun.String()); len(rows) != 1 || rows[0].ID != mineAP {
		t.Errorf("view=user on their own run = %+v, want the one approval %s", rows, mineAP)
	}
	if rows := list("run_id=" + foreignRun.String()); len(rows) != 1 || rows[0].ID != foreignAP {
		t.Errorf("no view, another person's run = %+v, want the one approval %s", rows, foreignAP)
	}
}
