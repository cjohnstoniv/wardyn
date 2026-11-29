// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A raise answered with an approval an identical call already spent: a keyed call is refused as already sent and
// asks no one; an unkeyed call asks once more, as it always did.
func TestMCPApproveEachKeyedLateRaiseOfASpentApprovalAsksNoOne(t *testing.T) {
	run := func(t *testing.T, opKey string) (*mcpFixture, *scriptCP, uuid.UUID) {
		t.Helper()
		cp := &scriptCP{}
		f, _ := newEachFixture(t)
		ownSet(t, &mcpApproveEachSecond, 20*time.Millisecond)
		ownSet(t, &holdPollInterval, time.Millisecond)
		f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 90}})
		newScriptCP(t, f.p, cp)
		scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		scope.OperationKey = opKey
		key := mcpTableKey(scope)
		a := uuid.New()
		t1 := &f.p.mcp.calls
		t1.admit(key)
		t.Cleanup(func() { t1.leave(key) }) // the slot keeps the spent set
		t1.install(key, a)
		t1.update(key, a, apApproved)
		if !t1.claim(key, a) {
			t.Fatal("claim a: want true")
		}
		cp.raise = func() uuid.UUID { return a }
		return f, cp, a
	}
	t.Run("keyed", func(t *testing.T) {
		f, cp, a := run(t, "step-1")
		rec := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(1, `{"id":"ENG-1"}`, `"step-1"`))
		wantText(t, rec, fmt.Sprintf(mcpCallTakenTogetherText, a))
		if got := findDecision(t, f.buf, ruleSourceMCPApprovalSent).ApprovalID; got == nil || *got != a {
			t.Errorf("the already-sent row names %v, want %v", got, a)
		}
		if got := cp.raised(); got != 1 {
			t.Errorf("raises = %d, want 1", got)
		}
		if n := f.up.hitCount(); n != 0 {
			t.Errorf("the MCP server got %d call(s), want 0", n)
		}
	})
	t.Run("unkeyed", func(t *testing.T) {
		f, cp, _ := run(t, "")
		rec := f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
		wantText(t, rec, mcpCallNoAskText)
		if got := cp.raised(); got != 2 {
			t.Errorf("raises = %d, want 2", got)
		}
		if n := f.up.hitCount(); n != 0 {
			t.Errorf("the MCP server got %d call(s), want 0", n)
		}
	})
}
