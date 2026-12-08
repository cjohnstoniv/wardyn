// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tool_arg_rules are checked at validatePolicySpec, the door every policy crosses: the stored policy write,
// the inline run policy, the default policy file and the composer's clamp.
func TestPolicyWriteRefusesBadToolArgRules(t *testing.T) {
	rule := func(tool, arg string, op types.ArgOp, value string) types.ToolArgRule {
		return types.ToolArgRule{Tool: tool, When: []types.ArgPredicate{{Arg: arg, Op: op, Value: json.RawMessage(value)}}}
	}
	spec := func(rules ...types.ToolArgRule) types.RunPolicySpec {
		return types.RunPolicySpec{MinConfinementClass: types.CC2, ToolArgRules: rules}
	}
	over := make([]types.ToolArgRule, types.MaxToolArgRules+1)
	for i := range over {
		over[i] = rule("mcp__github__create_issue", "/n", types.ArgOpEq, "1")
	}
	good := rule("mcp__github__create_issue", "/repo", types.ArgOpIn, `["org/a","org/b"]`)
	if err := validatePolicySpec(spec(good)); err != nil {
		t.Fatalf("refused a valid rule: %v", err)
	}
	for _, tc := range []struct {
		name string
		spec types.RunPolicySpec
	}{
		{"a bad op", spec(rule("mcp__github__create_issue", "/repo", "regex", `"o.*"`))},
		{"a bad pointer", spec(rule("mcp__github__create_issue", "repo", types.ArgOpEq, `"x"`))},
		{"a non-MCP tool", spec(rule("Bash", "/cmd", types.ArgOpEq, `"ls"`))},
		{"a wildcard tool", spec(rule("*", "/cmd", types.ArgOpEq, `"ls"`))},
		{"a value of the wrong type", spec(rule("mcp__github__create_issue", "/n", types.ArgOpMin, `"5"`))},
		{"over the cap", spec(over...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePolicySpec(tc.spec)
			if err == nil || !strings.Contains(err.Error(), "tool_arg_rules") {
				t.Fatalf("validatePolicySpec = %v, want a refusal naming tool_arg_rules", err)
			}
		})
	}
	// The stored policy door answers 400 and names the field.
	h := newHarness(t)
	w := do(t, h.srv, http.MethodPost, "/api/v1/policies", adminToken,
		`{"name":"p","spec":{"min_confinement_class":"CC2","tool_arg_rules":[{"tool":"Bash","when":[{"arg":"/cmd","op":"eq","value":"ls"}]}]}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "tool_arg_rules") {
		t.Fatalf("POST /policies = %d %s, want 400 naming tool_arg_rules", w.Code, w.Body.String())
	}
	// The inline run policy door answers 400 and names the field.
	w = do(t, h.srv, http.MethodPost, "/api/v1/runs", adminToken,
		`{"agent":"claude-code","inline_policy":{"min_confinement_class":"CC2","tool_arg_rules":[{"tool":"Bash","when":[{"arg":"/cmd","op":"eq","value":"ls"}]}]}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "tool_arg_rules") {
		t.Fatalf("POST /runs inline_policy = %d %s, want 400 naming tool_arg_rules", w.Code, w.Body.String())
	}
}
