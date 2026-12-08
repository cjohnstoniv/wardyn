// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Argument rules compose by keeping every layer's rule (types.AppendToolArgRules): a rule only refuses, so
// the composition of two layers fails a call either layer's rules fail.

const argTool = "mcp__github__create_issue"

func argRuleOn(tool, arg, value string) types.ToolArgRule {
	return types.ToolArgRule{Tool: tool, When: []types.ArgPredicate{{Arg: arg, Op: types.ArgOpEq, Value: json.RawMessage(value)}}}
}

func TestMeetToolArgRulesAppends(t *testing.T) {
	a := []types.ToolArgRule{argRuleOn(argTool, "/repo", `"org/a"`)}
	b := []types.ToolArgRule{argRuleOn(argTool, "/title", `"t"`)}
	compose := func(base, ov []types.ToolArgRule) []types.ToolArgRule {
		out, _, err := ApplyOverlay(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: base}}, Overlay{Ceiling: types.CeilingOverlay{ToolArgRules: &ov}})
		if err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}
		return out.Ceiling.ToolArgRules
	}
	ab, ba := compose(a, b), compose(b, a)
	if len(ab) != 2 || !reflect.DeepEqual(ab, ba) {
		t.Fatalf("both layers' rules must stay, whichever comes first:\n a,b = %+v\n b,a = %+v", ab, ba)
	}
	for _, args := range []string{`{"repo":"org/a","title":"x"}`, `{"repo":"org/b","title":"t"}`} {
		if failed, _ := types.EvalToolArgs(ab, []string{argTool}, json.RawMessage(args)); failed == nil {
			t.Errorf("%s passed although one layer's rule fails it", args)
		}
	}
	if failed, _ := types.EvalToolArgs(ab, []string{argTool}, json.RawMessage(`{"repo":"org/a","title":"t"}`)); failed != nil {
		t.Errorf("a call both layers allow was refused: %+v", failed)
	}
	if err := ValidateOverlay(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: a}}, Overlay{Ceiling: types.CeilingOverlay{ToolArgRules: &b}}); err != nil {
		t.Errorf("ValidateOverlay refused a rule that only narrows: %v", err)
	}
	// No overlay rules change nothing.
	out, _, err := ApplyOverlay(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: a}}, Overlay{})
	if err != nil || !reflect.DeepEqual(out.Ceiling.ToolArgRules, a) {
		t.Errorf("an overlay with no rules: err %v, rules %+v", err, out.Ceiling.ToolArgRules)
	}
}

func TestMeetToolArgRulesRefusesAMalformedRule(t *testing.T) {
	for name, bad := range map[string]types.ToolArgRule{
		"a bad op":       {Tool: argTool, When: []types.ArgPredicate{{Arg: "/a", Op: "regex", Value: json.RawMessage(`"x"`)}}},
		"a bad pointer":  argRuleOn(argTool, "a", `1`),
		"a non-MCP tool": argRuleOn("Bash", "/a", `1`),
	} {
		ov := []types.ToolArgRule{bad}
		_, _, err := ApplyOverlay(Authority{}, Overlay{Ceiling: types.CeilingOverlay{ToolArgRules: &ov}})
		if oe, ok := err.(*OverlayError); !ok || oe.Reason != ReasonOverlayInvalid || oe.Field != "tool_arg_rules" {
			t.Errorf("%s: err = %v, want %s on tool_arg_rules", name, err, ReasonOverlayInvalid)
		}
	}
}

func TestMeetToolArgRulesOverCapUnsatisfiable(t *testing.T) {
	rules := func(from, n int) []types.ToolArgRule {
		out := make([]types.ToolArgRule, n)
		for i := range out {
			out[i] = argRuleOn(argTool, "/a", fmt.Sprint(from+i))
		}
		return out
	}
	base, ov := rules(0, types.MaxToolArgRules), rules(types.MaxToolArgRules, 1)
	_, _, err := ApplyOverlay(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: base}}, Overlay{Ceiling: types.CeilingOverlay{ToolArgRules: &ov}})
	if oe, ok := err.(*OverlayError); !ok || oe.Reason != ReasonOverlayUnsatisfiable || oe.Field != "tool_arg_rules" {
		t.Fatalf("err = %v, want %s on tool_arg_rules", err, ReasonOverlayUnsatisfiable)
	}
	// A rule the base already holds adds nothing, so the cap is not passed.
	dup := base[:1]
	if _, _, err := ApplyOverlay(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: base}}, Overlay{Ceiling: types.CeilingOverlay{ToolArgRules: &dup}}); err != nil {
		t.Errorf("a duplicate rule must not count twice: %v", err)
	}
}

func TestClampAppendsCeilingToolArgRules(t *testing.T) {
	prop := []types.ToolArgRule{argRuleOn(argTool, "/title", `"t"`)}
	ceil := []types.ToolArgRule{argRuleOn(argTool, "/repo", `"org/a"`)}
	ab, _ := Clamp(types.RunPolicySpec{ToolArgRules: prop}, types.RunPolicySpec{ToolArgRules: ceil}, types.GovernanceLimits{})
	ba, _ := Clamp(types.RunPolicySpec{ToolArgRules: ceil}, types.RunPolicySpec{ToolArgRules: prop}, types.GovernanceLimits{})
	if len(ab.ToolArgRules) != 2 || !reflect.DeepEqual(ab.ToolArgRules, ba.ToolArgRules) {
		t.Fatalf("clamp must keep both, in one order:\n %+v\n %+v", ab.ToolArgRules, ba.ToolArgRules)
	}
	// A proposal that carries none still gets the ceiling's; a ceiling with none adds none.
	only, _ := Clamp(types.RunPolicySpec{}, types.RunPolicySpec{ToolArgRules: ceil}, types.GovernanceLimits{})
	if !reflect.DeepEqual(only.ToolArgRules, ceil) {
		t.Errorf("a proposal with no rules must get the ceiling's: %+v", only.ToolArgRules)
	}
	none, _ := Clamp(types.RunPolicySpec{ToolArgRules: prop}, types.RunPolicySpec{}, types.GovernanceLimits{})
	if !reflect.DeepEqual(none.ToolArgRules, prop) {
		t.Errorf("a ceiling with no rules must leave the proposal's: %+v", none.ToolArgRules)
	}
	// The result shares nothing with the proposal.
	none.ToolArgRules[0].When[0].Value[0] = '"'
	if string(prop[0].When[0].Value) != `"t"` {
		t.Error("clamp's result aliases the proposal")
	}
}

func TestLeqToolArgRules(t *testing.T) {
	r1 := argRuleOn(argTool, "/repo", `"org/a"`)
	r2 := argRuleOn(argTool, "/title", `"t"`)
	spec := func(rules ...types.ToolArgRule) types.RunPolicySpec { return types.RunPolicySpec{ToolArgRules: rules} }
	var none types.GovernanceLimits
	if !Leq(spec(r1, r2), spec(r1), none, none) {
		t.Error("a with an extra rule must be within b")
	}
	if Leq(spec(r1), spec(r1, r2), none, none) {
		t.Error("a missing b's rule must not be within b")
	}
	if Leq(spec(), spec(r1), none, none) {
		t.Error("no rules must not be within a policy that has one")
	}
	if !Leq(spec(r1, r2), spec(r2, r1), none, none) || !Leq(spec(r2, r1), spec(r1, r2), none, none) {
		t.Error("leq reads the order of rules")
	}
}

func TestSponsorCapKeepsToolArgRules(t *testing.T) {
	// OverlayOf is how an authority's ceiling becomes a meet's overlay; without its tool_arg_rules a meet drops them.
	rules := []types.ToolArgRule{argRuleOn(argTool, "/repo", `"org/a"`)}
	ov := OverlayOf(Authority{Ceiling: types.RunPolicySpec{ToolArgRules: rules}})
	out, _, err := ApplyOverlay(Authority{}, ov)
	if err != nil || !reflect.DeepEqual(out.Ceiling.ToolArgRules, rules) {
		t.Fatalf("err %v, rules %+v", err, out.Ceiling.ToolArgRules)
	}
}
