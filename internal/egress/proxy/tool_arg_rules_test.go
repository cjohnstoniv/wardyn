// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tool_arg_rules refuse an MCP call by its arguments, on the broker's wire and at the permission tool.

const argRuleTool = "mcp__linear__create_issue"

func teamRule(tool, team string) types.ToolArgRule {
	return types.ToolArgRule{Tool: tool, When: []types.ArgPredicate{{Arg: "/team", Op: types.ArgOpEq, Value: json.RawMessage(`"` + team + `"`)}}}
}

func argRuleSpec(rules ...types.ToolArgRule) types.RunPolicySpec {
	return types.RunPolicySpec{ToolArgRules: rules}
}

// mcpCallWith is a tools/call whose arguments are exactly args.
func mcpCallWith(id int, tool, args string) string {
	b, _ := json.Marshal(tool)
	return `{"jsonrpc":"2.0","id":` + string(rune('0'+id)) + `,"method":"tools/call","params":{"name":` + string(b) + `,"arguments":` + args + `}}`
}

// refusedError is the JSON-RPC error message of a refused single call.
func refusedError(t *testing.T, body string) (id int, code int, msg string) {
	t.Helper()
	var one struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &one); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return one.ID, one.Error.Code, one.Error.Message
}

func TestMCPToolArgRuleRefusesCall(t *testing.T) {
	f := newMCPFixture(t, argRuleSpec(teamRule(argRuleTool, "ENG")), nil, nil)
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(7, "create_issue", `{"team":"SECRET-OPS"}`))
	id, code, msg := refusedError(t, rec.Body.String())
	if rec.Code != http.StatusOK || id != 7 || code != mcpBlockedCode || f.up.hitCount() != 0 {
		t.Fatalf("status %d id %d code %d, upstream hits %d; want the -32001 error for id 7 and nothing sent", rec.Code, id, code, f.up.hitCount())
	}
	for _, want := range []string{argRuleTool, "/team", "eq"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(rec.Body.String(), "SECRET-OPS") || strings.Contains(rec.Body.String(), `"ENG"`) {
		t.Errorf("the refusal carries a value: %q", rec.Body)
	}
	d := wantDecision(t, f.buf, egress.Deny, ruleSourceMCPToolArgDeny)
	if !strings.Contains(d.Cause, "/team") || strings.Contains(d.Cause, "SECRET-OPS") || strings.Contains(f.buf.String(), "SECRET-OPS") {
		t.Errorf("the row's cause %q must name the pointer and never the value", d.Cause)
	}
	// A call that meets the rule is sent, and so is another tool.
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(1, "create_issue", `{"team":"ENG"}`)); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("a call that meets the rule: status %d, hits %d; want it sent", rec.Code, f.up.hitCount())
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(2, "list_issues", `{"team":"OPS"}`)); rec.Code != http.StatusOK || f.up.hitCount() != 2 {
		t.Fatalf("a tool no rule names: status %d, hits %d; want it sent", rec.Code, f.up.hitCount())
	}
	// A missing or mistyped argument fails the rule.
	for _, args := range []string{`{}`, `{"team":1}`, `{"other":"ENG"}`, `[]`, `null`} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(3, "create_issue", args)); !strings.Contains(rec.Body.String(), argRuleTool) || f.up.hitCount() != 2 {
			t.Errorf("arguments %s: %q, hits %d; want refused", args, rec.Body, f.up.hitCount())
		}
	}
	// A call with no arguments member reads as {}.
	none := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_issue"}}`
	if rec := f.post(t, mcpToken("codex-cli"), "linear", none); !strings.Contains(rec.Body.String(), argRuleTool) || f.up.hitCount() != 2 {
		t.Errorf("no arguments: %q, hits %d; want refused", rec.Body, f.up.hitCount())
	}
}

func TestMCPToolArgRuleBatchRefusedWhole(t *testing.T) {
	f := newMCPFixture(t, argRuleSpec(teamRule(argRuleTool, "ENG")), nil, nil)
	batch := "[" + mcpCallWith(1, "list_issues", `{}`) + "," + mcpCallWith(2, "create_issue", `{"team":"OPS"}`) + "]"
	rec := f.post(t, mcpToken("codex-cli"), "linear", batch)
	var many []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &many); err != nil || len(many) != 2 || f.up.hitCount() != 0 {
		t.Fatalf("batch: %q (%v), hits %d; want two errors and none sent", rec.Body, err, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPToolArgDeny)
}

func TestMCPToolArgRuleRepeatedKeysRefused(t *testing.T) {
	f := newMCPFixture(t, argRuleSpec(teamRule(argRuleTool, "ENG")), nil, nil)
	for name, body := range map[string]string{
		"arguments":      mcpCallWith(1, "create_issue", `{"team":"ENG","team":"OPS"}`),
		"nested":         mcpCallWith(1, "create_issue", `{"team":"ENG","x":{"a":1,"a":2}}`),
		"params":         `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_issue","arguments":{"team":"ENG"},"_meta":{"k":1,"k":2}}}`,
		"member spelled": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_issue","arguments":{"team":"OPS"},"Arguments":{"team":"ENG"}}}`,
	} {
		rec := f.post(t, mcpToken("codex-cli"), "linear", body)
		if !strings.Contains(rec.Body.String(), argRuleTool) || f.up.hitCount() != 0 {
			t.Errorf("%s: %q forwarded=%v; want refused", name, rec.Body, f.up.hitCount() != 0)
		}
	}
	// A tool no rule names keeps today's behaviour: the repeat is not the arguments rules' to refuse.
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(2, "list_issues", `{"a":1,"a":2}`)); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("a tool no rule names: status %d hits %d; want it sent", rec.Code, f.up.hitCount())
	}
}

func TestMCPToolArgRuleFoldedKeyRefused(t *testing.T) {
	f := newMCPFixture(t, argRuleSpec(teamRule(argRuleTool, "ENG")), nil, nil)
	for name, args := range map[string]string{
		"capital after": `{"team":"ENG","Team":"OPS"}`,
		"capital first": `{"TEAM":"OPS","team":"ENG"}`,
		"only folded":   `{"Team":"ENG"}`,
	} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(1, "create_issue", args)); !strings.Contains(rec.Body.String(), argRuleTool) || f.up.hitCount() != 0 {
			t.Errorf("%s: %q forwarded=%v; want refused", name, rec.Body, f.up.hitCount() != 0)
		}
	}
	// A folded key off the predicate's path is not the rule's to refuse.
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(2, "create_issue", `{"team":"ENG","Other":1,"other":2}`)); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("a folded key off the path: status %d hits %d; want it sent", rec.Code, f.up.hitCount())
	}
}

func TestMCPToolArgRulePassGoesToToolRules(t *testing.T) {
	spec := argRuleSpec(teamRule(argRuleTool, "ENG"))
	spec.ToolRules = []types.ToolRule{{Tool: argRuleTool, Effect: types.ToolDeny}}
	f := newMCPFixture(t, spec, nil, nil)
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(1, "create_issue", `{"team":"ENG"}`)); !strings.Contains(rec.Body.String(), mcpBlockedMessage) || f.up.hitCount() != 0 {
		t.Fatalf("passing arguments under a tool_rules deny: %q, hits %d; want the tool_rules refusal", rec.Body, f.up.hitCount())
	}
	wantDecision(t, f.buf, egress.Deny, ruleSourceMCPToolDeny)
	// An allow in tool_rules never lets a failing call through.
	spec.ToolRules = []types.ToolRule{{Tool: argRuleTool, Effect: types.ToolAllow}}
	g := newMCPFixture(t, spec, nil, nil)
	if rec := g.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(1, "create_issue", `{"team":"OPS"}`)); !strings.Contains(rec.Body.String(), argRuleTool) || g.up.hitCount() != 0 {
		t.Fatalf("failing arguments under a tool_rules allow: %q, hits %d; want refused", rec.Body, g.up.hitCount())
	}
	wantDecision(t, g.buf, egress.Deny, ruleSourceMCPToolArgDeny)
}

// TestMCPToolArgRuleMatchesHarnessSpellings: a rule written as a harness shows the tool holds on the tool's
// wire name, as a tool_rules deny does (admin.delete is shown as admin_delete, admin-purge as admin_purge).
func TestMCPToolArgRuleMatchesHarnessSpellings(t *testing.T) {
	f := newMCPFixture(t, argRuleSpec(teamRule("mcp__linear__admin_delete", "ENG"), teamRule("mcp__linear__admin_purge", "ENG")), nil, nil)
	for _, tool := range []string{"admin.delete", "admin-purge", "admin_delete"} {
		if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(1, tool, `{"team":"OPS"}`)); !strings.Contains(rec.Body.String(), "mcp__linear__admin_") || f.up.hitCount() != 0 {
			t.Errorf("%s: %q hits %d; want refused", tool, rec.Body, f.up.hitCount())
		}
	}
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCallWith(2, "admin.delete", `{"team":"ENG"}`)); rec.Code != http.StatusOK || f.up.hitCount() != 1 {
		t.Fatalf("a call that meets the rule: status %d hits %d", rec.Code, f.up.hitCount())
	}
}

func TestToolGateArgRuleDenies(t *testing.T) {
	spec := argRuleSpec(teamRule(argRuleTool, "ENG"))
	spec.ToolRules = []types.ToolRule{{Tool: argRuleTool, Effect: types.ToolAllow}, {Tool: "Bash", Effect: types.ToolAllow}}
	f := newMCPFixture(t, spec, nil, nil)
	for _, input := range []string{`{"team":"OPS"}`, `{}`, `{"team":1}`, `{"team":"ENG","team":"OPS"}`, `{"team":"ENG","Team":"OPS"}`, ``} {
		wantGateDecision(t, gatePost(t, f, argRuleTool, input), "DENIED")
		d := findDecision(t, f.buf, ruleSourceToolArgDeny)
		if d.Decision != egress.Deny || d.MatchedRule != argRuleTool || strings.Contains(d.Cause, "OPS") {
			t.Errorf("input %q: decision %+v; want a deny matched to the rule's tool with no value", input, d)
		}
		f.buf.Reset()
	}
	// Arguments that meet the rule go on to tool_rules, which allows them; a tool no rule names is untouched.
	wantGateDecision(t, gatePost(t, f, argRuleTool, `{"team":"ENG"}`), "APPROVED")
	findDecision(t, f.buf, ruleSourceToolAllow)
	wantGateDecision(t, gatePost(t, f, "Bash", `{"team":"OPS"}`), "APPROVED")
}

func TestProxyRefusesMalformedToolArgRulesAtStart(t *testing.T) {
	rules := func(tool, op, arg, value string) []any {
		return []any{map[string]any{"tool": tool, "when": []any{map[string]any{"arg": arg, "op": op, "value": json.RawMessage(value)}}}}
	}
	for name, tc := range map[string]struct {
		rules   []any
		refused bool
	}{
		"valid":          {rules(argRuleTool, "eq", "/team", `"ENG"`), false},
		"unknown op":     {rules(argRuleTool, "regex", "/team", `"E.*"`), true},
		"bad pointer":    {rules(argRuleTool, "eq", "team", `"ENG"`), true},
		"non MCP tool":   {rules("Bash", "eq", "/team", `"ENG"`), true},
		"wildcard tool":  {rules("*", "eq", "/team", `"ENG"`), true},
		"bad value type": {rules(argRuleTool, "min", "/n", `"5"`), true},
	} {
		_, err := LoadConfigBytes(baseConfigJSON(t, map[string]any{"policy": map[string]any{"tool_arg_rules": tc.rules}}))
		if (err != nil) != tc.refused || (tc.refused && !strings.Contains(err.Error(), "tool_arg_rules")) {
			t.Errorf("%s: err = %v, want refused %v", name, err, tc.refused)
		}
	}
}
