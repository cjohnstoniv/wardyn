// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// declineFixture is an approve_each MCP call with a window long enough to outlast the test, and the table key
// and call hash its approvals are filed under.
func declineFixture(t *testing.T) (f *mcpFixture, cp *eachCP, c *mcpCalls, key, hash string) {
	t.Helper()
	f, cp = newEachFixture(t)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 300}})
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, cp, &f.p.mcp.calls, mcpTableKey(scope), scope.CallSHA256
}

// wantDeclinedBy wants the call refused as the run's no did, with nothing sent.
func wantDeclinedBy(t *testing.T, f *mcpFixture, did uuid.UUID) {
	t.Helper()
	rec := f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
	wantText(t, rec, "A person declined this call")
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("the MCP server got %d call(s), want 0", n)
	}
	if got := findDecision(t, f.buf, ruleSourceMCPApprovalDenied).ApprovalID; got == nil || *got != did {
		t.Errorf("the denied row names %v, want %v", got, did)
	}
}

func TestMCPApproveEachRunDeclineBeforeApprovedSpend(t *testing.T) {
	f, cp, c, key, hash := declineFixture(t)
	a, did := uuid.New(), uuid.New()
	c.gateEnter(key)
	c.file(key, a)
	c.update(key, a, apApproved)
	c.gateLeave(key)
	var once sync.Once
	c.decideHook = func(id uuid.UUID) {
		if id == uuid.Nil {
			once.Do(func() { c.decline(hash, did) })
		}
	}
	wantDeclinedBy(t, f, did)
	if id, st := c.look(key); id != a || st != apApproved {
		t.Errorf("look = (%v, %v), want %v approved: a declined call spends nothing", id, st, a)
	}
	if n := cp.count(); n != 0 {
		t.Errorf("approvals raised = %d, want 0", n)
	}
}

func TestMCPApproveEachRunDeclineBeforePolledClaim(t *testing.T) {
	f, cp, c, key, hash := declineFixture(t)
	did := uuid.New()
	cp.newState = types.ApprovalApproved
	var once sync.Once
	c.decideHook = func(id uuid.UUID) {
		if id != uuid.Nil {
			once.Do(func() { c.decline(hash, did) })
		}
	}
	wantDeclinedBy(t, f, did)
	if n := cp.count(); n != 1 {
		t.Fatalf("approvals raised = %d, want 1", n)
	}
	if id, st := c.look(key); id != cp.snapshot()[0].id || st != apApproved {
		t.Errorf("look = (%v, %v), want the raised row approved and unspent", id, st)
	}
}
