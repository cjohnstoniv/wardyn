// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Walls for a runner over Postgres (runner_walls.go): who may read and write them on which route, what a write
// refuses, what is audited, and the approve gate's refusal of a host a runner's walls or an agent's rules deny.

const runnerWallsOwner = "sub-user" // govEnv's member, e.user

// runnerWallsRunner stores a registered runner of kind: a person's runner owned by runnerWallsOwner, or an
// organisation's.
func runnerWallsRunner(t *testing.T, e *govEnv, kind types.RunnerOwnerKind) uuid.UUID {
	t.Helper()
	id := uuid.New()
	owner := runnerWallsOwner
	if kind == types.RunnerOwnerOrg {
		owner = ""
	}
	if _, err := e.pg.CreateRunner(context.Background(), types.Runner{ID: id, Owner: owner, OwnerKind: kind, Name: "runner-" + id.String()[:4],
		PublicKey: make([]byte, 32), KeyFingerprint: "fp-" + id.String(), Version: "0.10.0", Limits: roomyRunnerLimits()}); err != nil {
		t.Fatalf("create runner: %v", err)
	}
	return id
}

func myRunnerWallsPath(id uuid.UUID) string  { return "/api/v1/me/runners/" + id.String() + "/walls" }
func orgRunnerWallsPath(id uuid.UUID) string { return "/api/v1/runners/" + id.String() + "/walls" }

// storedRunnerWalls is the version and the denied sites stored for the runner, 0 and nil when none.
func storedRunnerWalls(t *testing.T, e *govEnv, id uuid.UUID) (int64, []string) {
	t.Helper()
	doc, found, err := e.pg.GetRunnerWalls(context.Background(), id)
	if err != nil {
		t.Fatalf("read the runner's walls: %v", err)
	}
	if !found {
		return 0, nil
	}
	var denied []string
	if doc.Spec.DeniedDomains != nil {
		denied = *doc.Spec.DeniedDomains
	}
	return doc.Version, denied
}

// TestRunnerWallsWrite_RefusesWidening_PG: a write that would widen a run is 400 walls_invalid naming the field,
// and nothing is saved.
func TestRunnerWallsWrite_RefusesWidening_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	id := runnerWallsRunner(t, e, types.RunnerOwnerPerson)
	for field, body := range map[string]string{
		"allow_all_egress": `{"spec":{"allow_all_egress":true},"version":0}`,
		"desktop.copy_out": `{"spec":{"desktop":{"copy_out":"allowed"}},"version":0}`,
		"tool_rules":       `{"spec":{"tool_rules":[{"tool":"Bash","effect":"allow"}]},"version":0}`,
	} {
		w := e.call(e.user, http.MethodPut, myRunnerWallsPath(id), body)
		if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonWallsInvalid || !strings.Contains(wallsErrorText(t, w), field) {
			t.Errorf("PUT %s = %d %s, want 400 %s naming %s", body, w.Code, w.Body, reasonWallsInvalid, field)
		}
	}
	if v, _ := storedRunnerWalls(t, e, id); v != 0 {
		t.Errorf("a refused write was saved at version %d", v)
	}
}

// TestRunnerWallsRoutes_WhoMayWrite_PG: a person's runner's walls are its owner's alone (anyone else, an admin
// included, gets 404 on the person route); an organisation's runner's walls are the security tier's (a member
// gets 403), and a stale version is 409.
func TestRunnerWallsRoutes_WhoMayWrite_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	mine := runnerWallsRunner(t, e, types.RunnerOwnerPerson)
	org := runnerWallsRunner(t, e, types.RunnerOwnerOrg)
	other := ssoSession(t, "sub-other", "other@corp.example", oidc.RoleUser)
	const body = `{"spec":{"denied_domains":["evil.example.com"]},"version":0}`

	if w := e.call(e.user, http.MethodGet, myRunnerWallsPath(mine), ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"spec":{}}` {
		t.Errorf("owner GET with no walls = %d %s, want 200 {\"spec\":{}}", w.Code, w.Body)
	}
	for name, c := range map[string]*http.Cookie{"another person": other, "a security admin": e.alice, "an admin": e.super} {
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			path := myRunnerWallsPath(mine)
			if m == http.MethodDelete {
				path += "?version=1"
			}
			if w := e.call(c, m, path, body); w.Code != http.StatusNotFound || wireReason(t, w) != reasonRunnerNotFound {
				t.Errorf("%s %s a person's runner's walls = %d %s, want 404 %s", name, m, w.Code, w.Body, reasonRunnerNotFound)
			}
		}
	}
	if w := e.call(e.user, http.MethodPut, myRunnerWallsPath(mine), body); w.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d %s, want 200", w.Code, w.Body)
	}
	if w := e.call(e.user, http.MethodPut, myRunnerWallsPath(mine), body); w.Code != http.StatusConflict || wireReason(t, w) != reasonRunnerWallsConflict {
		t.Errorf("owner PUT at a stale version = %d %s, want 409 %s", w.Code, w.Body, reasonRunnerWallsConflict)
	}
	w := e.call(e.user, http.MethodGet, myRunnerWallsPath(mine), "")
	var doc struct {
		Spec      types.PersonalWallsSpec `json:"spec"`
		Version   int64                   `json:"version"`
		UpdatedAt string                  `json:"updated_at"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc.Version != 1 || doc.UpdatedAt == "" || doc.Spec.DeniedDomains == nil {
		t.Errorf("owner GET = %d %s, want the walls at version 1 with updated_at", w.Code, w.Body)
	}
	if w := e.call(e.user, http.MethodGet, myRunnerWallsPath(org), ""); w.Code != http.StatusNotFound {
		t.Errorf("a member reading an organisation's runner on the person route = %d %s, want 404", w.Code, w.Body)
	}
	if w := e.call(e.user, http.MethodPut, orgRunnerWallsPath(org), body); w.Code != http.StatusForbidden {
		t.Errorf("a member writing an organisation's runner's walls = %d %s, want 403", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, orgRunnerWallsPath(org), body); w.Code != http.StatusOK {
		t.Errorf("a security admin writing an organisation's runner's walls = %d %s, want 200", w.Code, w.Body)
	}
	if w := e.call(e.super, http.MethodPut, orgRunnerWallsPath(org), `{"spec":{"denied_domains":["worse.example.com"]},"version":1}`); w.Code != http.StatusOK {
		t.Errorf("an admin writing an organisation's runner's walls = %d %s, want 200", w.Code, w.Body)
	}
	if v, denied := storedRunnerWalls(t, e, org); v != 2 || len(denied) != 1 || denied[0] != "worse.example.com" {
		t.Errorf("the organisation's runner's walls = v%d %v, want v2 worse.example.com", v, denied)
	}
	if w := e.call(e.user, http.MethodDelete, myRunnerWallsPath(mine)+"?version=1", ""); w.Code != http.StatusNoContent {
		t.Errorf("owner DELETE = %d %s, want 204", w.Code, w.Body)
	}
	if v, _ := storedRunnerWalls(t, e, mine); v != 0 {
		t.Errorf("the deleted walls are still stored at version %d", v)
	}
}

// TestRunnerWallsRoutes_OrgRoutesRefuseAPersonsRunner_PG: the organisation routes take an organisation's runner
// only: an admin's GET, PUT and DELETE of a person's runner's walls each answer 404 and write nothing.
func TestRunnerWallsRoutes_OrgRoutesRefuseAPersonsRunner_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	ctx := context.Background()
	mine := runnerWallsRunner(t, e, types.RunnerOwnerPerson)
	if _, err := e.pg.PutRunnerWalls(ctx, mine, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, runnerWallsOwner, 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*http.Cookie{e.alice, e.super} {
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			path, body := orgRunnerWallsPath(mine), `{"spec":{},"version":1}`
			if m == http.MethodDelete {
				path, body = path+"?version=1", ""
			}
			if w := e.call(c, m, path, body); w.Code != http.StatusNotFound || wireReason(t, w) != reasonRunnerNotFound {
				t.Errorf("%s of a person's runner's walls on the organisation route = %d %s, want 404 %s", m, w.Code, w.Body, reasonRunnerNotFound)
			}
		}
	}
	if v, denied := storedRunnerWalls(t, e, mine); v != 1 || len(denied) != 1 || denied[0] != "evil.example.com" {
		t.Errorf("the person's runner's walls = v%d %v, want them unchanged", v, denied)
	}
	if n := len(e.audits(auditRunnerWallsSet)) + len(e.audits(auditRunnerWallsDelete)); n != 0 {
		t.Errorf("%d walls audit rows for refused requests, want none", n)
	}
}

// TestRunnerWallsRoutes_Audited_PG: a write and a delete each write one row naming the runner, with the knob
// names and list sizes only, never the lists.
func TestRunnerWallsRoutes_Audited_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	mine := runnerWallsRunner(t, e, types.RunnerOwnerPerson)
	if w := e.call(e.user, http.MethodPut, myRunnerWallsPath(mine), `{"spec":{"denied_domains":["evil.example.com"],"recording":"terminal"},"version":0}`); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.user, http.MethodDelete, myRunnerWallsPath(mine)+"?version=1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
	set, del := e.audits(auditRunnerWallsSet), e.audits(auditRunnerWallsDelete)
	if len(set) != 1 || len(del) != 1 || set[0].Target != mine.String() || del[0].Target != mine.String() ||
		set[0].Actor != runnerWallsOwner || del[0].Actor != runnerWallsOwner {
		t.Fatalf("audit rows set %+v delete %+v, want one each naming the runner, by its owner", set, del)
	}
	var data map[string]any
	if err := json.Unmarshal(set[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	knobs, _ := data["knobs"].([]any)
	if len(knobs) != 2 || data["denied_domains"] != float64(1) || data["version"] != float64(1) || strings.Contains(string(set[0].Data), "evil.example.com") {
		t.Errorf("set row data %s, want the knob names and list sizes, never the sites", set[0].Data)
	}
}

// runnerWallsApproval stores a RUNNING run of the owner on runnerID (nil for none) and answers it with a
// function that raises an egress approval of a host for it.
func runnerWallsApproval(t *testing.T, e *govEnv, runnerID *uuid.UUID) (types.AgentRun, func(string) uuid.UUID) {
	t.Helper()
	run, err := e.pg.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: runnerWallsOwner, Agent: "claude-code",
		ConfinementClass: types.CC3, State: types.RunRunning, RunnerTarget: "docker", Task: "t", RunnerID: runnerID})
	if err != nil {
		t.Fatal(err)
	}
	return run, func(host string) uuid.UUID {
		ap, err := e.h.approvals.Request(context.Background(), types.ApprovalRequest{RunID: run.ID, Kind: types.ApprovalEgressDomain,
			RequestedScope: json.RawMessage(`{"host":"` + host + `"}`)})
		if err != nil {
			t.Fatal(err)
		}
		return ap.ID
	}
}

// wallsPendingRow is row id of the decider's GET /approvals.
func wallsPendingRow(t *testing.T, srv *Server, c *http.Cookie, id uuid.UUID) types.ApprovalRequest {
	t.Helper()
	w := doSSO(t, srv, http.MethodGet, "/api/v1/approvals?state=PENDING", c, "")
	var rows []types.ApprovalRequest
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
		t.Fatalf("GET /approvals = %d %s", w.Code, w.Body)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("GET /approvals has no row %s: %s", id, w.Body)
	return types.ApprovalRequest{}
}

func wallsApprove(t *testing.T, srv *Server, c *http.Cookie, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return doSSO(t, srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/approve", c, `{}`)
}

// TestRunnerWallsAdmitApproval_DeniedHostRefused_PG: no decider admits a host the walls of the run's runner deny
// (403 runner_walls_host); the row is marked with the runner layer and names the runner; another host is
// admitted.
func TestRunnerWallsAdmitApproval_DeniedHostRefused_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	org := runnerWallsRunner(t, e, types.RunnerOwnerOrg)
	if _, err := e.pg.PutRunnerWalls(context.Background(), org, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, govSubAlice, 0); err != nil {
		t.Fatal(err)
	}
	_, ask := runnerWallsApproval(t, e, &org)
	decider := e.otherServer(func(c *Config) { c.Approvals = e.h.approvals })
	denied := ask("evil.example.com")
	row := wallsPendingRow(t, decider, e.super, denied)
	if !row.WallsBlock || row.WallsBlockLayer != types.WallsBlockRunnerLayer || row.WallsBlockRunner == nil ||
		row.WallsBlockRunner.ID != org || row.WallsBlockRunner.OwnerKind != types.RunnerOwnerOrg || row.WallsBlockRunner.Owner != "" {
		t.Errorf("the row = %+v, want walls_block on the runner layer naming the organisation's runner", row)
	}
	if w := wallsApprove(t, decider, e.alice, denied); w.Code != http.StatusForbidden || wireReason(t, w) != reasonRunnerWallsHost {
		t.Errorf("approving a host the runner's walls deny = %d %s, want 403 %s", w.Code, w.Body, reasonRunnerWallsHost)
	}
	if w := wallsApprove(t, decider, e.alice, ask("github.com")); w.Code != http.StatusOK {
		t.Errorf("approving a host the runner's walls do not deny = %d %s, want 200", w.Code, w.Body)
	}
}

// TestAgentRulesAdmitApproval_DeniedHostRefused_PG: no decider admits a host an agent rule of the run denies (403
// agent_rules_host); the row is marked with the agent rules layer and the agent's name.
func TestAgentRulesAdmitApproval_DeniedHostRefused_PG(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	if _, err := e.pg.PutAgentRules(context.Background(), types.AgentRules{Harness: "claude-code",
		Spec: types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, UpdatedBy: govSubAlice}, 0); err != nil {
		t.Fatal(err)
	}
	_, ask := runnerWallsApproval(t, e, nil)
	decider := e.otherServer(func(c *Config) { c.Approvals = e.h.approvals })
	denied := ask("evil.example.com")
	if row := wallsPendingRow(t, decider, e.super, denied); !row.WallsBlock || row.WallsBlockLayer != types.WallsBlockAgentRules || row.WallsBlockName != agentDisplay("claude-code") {
		t.Errorf("the row = %+v, want walls_block on the agent rules layer naming %s", row, agentDisplay("claude-code"))
	}
	w := wallsApprove(t, decider, e.alice, denied)
	if w.Code != http.StatusForbidden || wireReason(t, w) != reasonAgentRulesHost || !strings.HasPrefix(wallsErrorText(t, w), "Your organisation's rules for ") {
		t.Errorf("approving a host an agent rule denies = %d %s, want 403 %s", w.Code, w.Body, reasonAgentRulesHost)
	}
	if w := wallsApprove(t, decider, e.alice, ask("github.com")); w.Code != http.StatusOK {
		t.Errorf("approving a host no rule denies = %d %s, want 200", w.Code, w.Body)
	}
}
