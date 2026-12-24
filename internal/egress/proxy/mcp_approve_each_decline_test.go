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

// declineFixture is an approve_each MCP call whose key and hash a test seeds before the call arrives.
func declineFixture(t *testing.T) (f *mcpFixture, cp *eachCP, c *mcpCalls, key, hash string) {
	t.Helper()
	f, cp = newEachFixture(t)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 300}})
	c = &f.p.mcp.calls
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatalf("callScope: %v", err)
	}
	return f, cp, c, mcpTableKey(scope), scope.CallSHA256
}

// A decline recorded after the call found an approved approval but before it spent it still refuses the call.
func TestMCPApproveEachRunDeclineBeforeApprovedSpend(t *testing.T) {
	f, cp, c, key, hash := declineFixture(t)
	a, did := uuid.New(), uuid.New()
	var once sync.Once
	c.gateEnter(key)
	c.install(key, a)
	c.update(key, a, apApproved)
	c.gateLeave(key)
	c.decideHook = func(id uuid.UUID) {
		if id == uuid.Nil {
			once.Do(func() { c.decline(hash, did) })
		}
	}
	rec := f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
	wantText(t, rec, "A person declined this call")
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("the call reached the MCP server %d times, want none", n)
	}
	if d := findDecision(t, f.buf, ruleSourceMCPApprovalDenied); d.ApprovalID == nil || *d.ApprovalID != did {
		t.Errorf("the denied row names %v, want %s", d.ApprovalID, did)
	}
	if id, st := c.look(key); id != a || st != apApproved {
		t.Errorf("look = (%s, %v), want the approval left unspent (%s, approved)", id, st, a)
	}
	if n := cp.count(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

// A decline recorded after the call read a yes but before it claimed it still refuses the call.
func TestMCPApproveEachRunDeclineBeforePolledClaim(t *testing.T) {
	f, cp, c, key, hash := declineFixture(t)
	did := uuid.New()
	var once sync.Once
	cp.newState = types.ApprovalApproved
	c.decideHook = func(id uuid.UUID) {
		if id != uuid.Nil {
			once.Do(func() { c.decline(hash, did) })
		}
	}
	rec := f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
	wantText(t, rec, "A person declined this call")
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("the call reached the MCP server %d times, want none", n)
	}
	if d := findDecision(t, f.buf, ruleSourceMCPApprovalDenied); d.ApprovalID == nil || *d.ApprovalID != did {
		t.Errorf("the denied row names %v, want %s", d.ApprovalID, did)
	}
	rows := cp.snapshot()
	if len(rows) != 1 {
		t.Fatalf("%d approvals raised, want 1", len(rows))
	}
	if id, st := c.look(key); id != rows[0].id || st != apApproved {
		t.Errorf("look = (%s, %v), want the approval left unspent (%s, approved)", id, st, rows[0].id)
	}
}
