// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func argRule(tool string, preds ...ArgPredicate) ToolArgRule {
	return ToolArgRule{Tool: tool, When: preds}
}

func pred(arg string, op ArgOp, value string) ArgPredicate {
	return ArgPredicate{Arg: arg, Op: op, Value: json.RawMessage(value)}
}

const testTool = "mcp__github__create_issue"

func TestValidateToolArgRules(t *testing.T) {
	long := "/" + strings.Repeat("a", MaxArgPointerBytes)
	deep := strings.Repeat("/a", MaxArgPointerTokens+1)
	many := make([]ArgPredicate, MaxArgPredicates+1)
	for i := range many {
		many[i] = pred("/a", ArgOpEq, `1`)
	}
	inMany := make([]string, MaxArgInValues+1)
	for i := range inMany {
		inMany[i] = fmt.Sprint(i)
	}
	over := make([]ToolArgRule, MaxToolArgRules+1)
	for i := range over {
		over[i] = argRule(testTool, pred("/a", ArgOpEq, `1`))
	}
	for _, tc := range []struct {
		name  string
		rules []ToolArgRule
		want  string // a substring of the refusal; "" when valid
	}{
		{"none", nil, ""},
		{"eq string", []ToolArgRule{argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`))}, ""},
		{"eq number bool null", []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `1.5`), pred("/b", ArgOpEq, `true`), pred("/c", ArgOpEq, `null`))}, ""},
		{"eq list refused", []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `[1]`))}, "scalar"},
		{"eq object refused", []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `{}`))}, "scalar"},
		{"eq missing value", []ToolArgRule{argRule(testTool, ArgPredicate{Arg: "/a", Op: ArgOpEq})}, "scalar"},
		{"in", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, `["x",2,null,false]`))}, ""},
		{"in empty", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, `[]`))}, "1 to 64"},
		{"in null", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, `null`))}, "list"},
		{"in scalar", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, `"x"`))}, "list"},
		{"in nested", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, `[[1]]`))}, "scalars"},
		{"in too many", []ToolArgRule{argRule(testTool, pred("/a", ArgOpIn, "["+strings.Join(inMany, ",")+"]"))}, "1 to 64"},
		{"prefix", []ToolArgRule{argRule(testTool, pred("/a", ArgOpPrefix, `"triage-"`))}, ""},
		{"prefix number", []ToolArgRule{argRule(testTool, pred("/a", ArgOpPrefix, `1`))}, "string"},
		{"min", []ToolArgRule{argRule(testTool, pred("/a", ArgOpMin, `-3.5e2`))}, ""},
		{"max string refused", []ToolArgRule{argRule(testTool, pred("/a", ArgOpMax, `"3"`))}, "number"},
		{"max huge exponent refused", []ToolArgRule{argRule(testTool, pred("/a", ArgOpMax, `1e999999999`))}, "number"},
		{"value over 1 KiB", []ToolArgRule{argRule(testTool, pred("/a", ArgOpPrefix, `"`+strings.Repeat("x", MaxArgValueBytes)+`"`))}, "bytes"},
		{"trailing data", []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `1 2`))}, "scalar"},
		{"unknown op", []ToolArgRule{argRule(testTool, pred("/a", "regex", `"x"`))}, "one of eq"},
		{"no op", []ToolArgRule{argRule(testTool, pred("/a", "", `"x"`))}, "one of eq"},
		{"pointer empty", []ToolArgRule{argRule(testTool, pred("", ArgOpEq, `1`))}, `start with "/"`},
		{"pointer relative", []ToolArgRule{argRule(testTool, pred("repo", ArgOpEq, `1`))}, `start with "/"`},
		{"pointer escapes", []ToolArgRule{argRule(testTool, pred("/a~0b/c~1d", ArgOpEq, `1`))}, ""},
		{"pointer bad escape", []ToolArgRule{argRule(testTool, pred("/a~2", ArgOpEq, `1`))}, "escapes"},
		{"pointer trailing tilde", []ToolArgRule{argRule(testTool, pred("/a~", ArgOpEq, `1`))}, "escapes"},
		{"pointer dash", []ToolArgRule{argRule(testTool, pred("/a/-", ArgOpEq, `1`))}, `"-"`},
		{"pointer index", []ToolArgRule{argRule(testTool, pred("/labels/0", ArgOpEq, `"x"`))}, ""},
		{"pointer long", []ToolArgRule{argRule(testTool, pred(long, ArgOpEq, `1`))}, "256"},
		{"pointer deep", []ToolArgRule{argRule(testTool, pred(deep, ArgOpEq, `1`))}, "16 tokens"},
		{"empty token key", []ToolArgRule{argRule(testTool, pred("/", ArgOpEq, `1`))}, ""},
		{"no conditions", []ToolArgRule{{Tool: testTool}}, "1 to 8"},
		{"too many conditions", []ToolArgRule{{Tool: testTool, When: many}}, "1 to 8"},
		{"wildcard tool", []ToolArgRule{argRule("*", pred("/a", ArgOpEq, `1`))}, "exact name"},
		{"pattern tool", []ToolArgRule{argRule("mcp__github__*", pred("/a", ArgOpEq, `1`))}, "exact name"},
		{"non MCP tool", []ToolArgRule{argRule("Bash", pred("/a", ArgOpEq, `1`))}, "exact name"},
		{"empty tool", []ToolArgRule{argRule("", pred("/a", ArgOpEq, `1`))}, "exact name"},
		{"over cap", over, "at most 64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateToolArgRules(tc.rules)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused a valid rule: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("accepted a rule that should be refused for %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("refusal %q lacks %q", err, tc.want)
			}
		})
	}
}

func TestEvalToolArgs(t *testing.T) {
	names := []string{testTool}
	for _, tc := range []struct {
		name string
		rule ToolArgRule
		args string
		pass bool
	}{
		{"eq string", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"repo":"org/a"}`, true},
		{"eq string differs", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"repo":"org/b"}`, false},
		{"eq number is not string", argRule(testTool, pred("/n", ArgOpEq, `1`)), `{"n":"1"}`, false},
		{"eq string is not number", argRule(testTool, pred("/n", ArgOpEq, `"1"`)), `{"n":1}`, false},
		{"eq number spellings", argRule(testTool, pred("/n", ArgOpEq, `1`)), `{"n":1.0}`, true},
		{"eq bool", argRule(testTool, pred("/b", ArgOpEq, `true`)), `{"b":true}`, true},
		{"eq bool vs string", argRule(testTool, pred("/b", ArgOpEq, `true`)), `{"b":"true"}`, false},
		{"eq null", argRule(testTool, pred("/z", ArgOpEq, `null`)), `{"z":null}`, true},
		{"eq null vs missing", argRule(testTool, pred("/z", ArgOpEq, `null`)), `{}`, false},
		{"in hit", argRule(testTool, pred("/repo", ArgOpIn, `["org/a","org/b"]`)), `{"repo":"org/b"}`, true},
		{"in miss", argRule(testTool, pred("/repo", ArgOpIn, `["org/a","org/b"]`)), `{"repo":"org/c"}`, false},
		{"in typed", argRule(testTool, pred("/n", ArgOpIn, `[1,"2"]`)), `{"n":2}`, false},
		{"prefix hit", argRule(testTool, pred("/labels/0", ArgOpPrefix, `"triage-"`)), `{"labels":["triage-a","x"]}`, true},
		{"prefix miss", argRule(testTool, pred("/labels/1", ArgOpPrefix, `"triage-"`)), `{"labels":["triage-a","x"]}`, false},
		{"prefix on number", argRule(testTool, pred("/n", ArgOpPrefix, `"1"`)), `{"n":12}`, false},
		{"min equal", argRule(testTool, pred("/n", ArgOpMin, `5`)), `{"n":5}`, true},
		{"min below", argRule(testTool, pred("/n", ArgOpMin, `5`)), `{"n":4.999}`, false},
		{"max equal", argRule(testTool, pred("/n", ArgOpMax, `5`)), `{"n":5}`, true},
		{"max above", argRule(testTool, pred("/n", ArgOpMax, `5`)), `{"n":5.0001}`, false},
		{"max exact past 2^53", argRule(testTool, pred("/n", ArgOpMax, `9007199254740992`)), `{"n":9007199254740993}`, false},
		{"min exact past 2^53", argRule(testTool, pred("/n", ArgOpMin, `9007199254740993`)), `{"n":9007199254740992}`, false},
		{"min exact past 2^53 equal", argRule(testTool, pred("/n", ArgOpMin, `9007199254740993`)), `{"n":9007199254740993}`, true},
		{"min on string", argRule(testTool, pred("/n", ArgOpMin, `5`)), `{"n":"9"}`, false},
		{"exponent spelling", argRule(testTool, pred("/n", ArgOpEq, `1000`)), `{"n":1e3}`, true},
		{"huge exponent in args", argRule(testTool, pred("/n", ArgOpMax, `5`)), `{"n":1e999999}`, false},
		{"missing pointer", argRule(testTool, pred("/repo", ArgOpEq, `"x"`)), `{"other":"x"}`, false},
		{"escape tilde", argRule(testTool, pred("/a~0b", ArgOpEq, `1`)), `{"a~b":1}`, true},
		{"escape slash", argRule(testTool, pred("/a~1b", ArgOpEq, `1`)), `{"a/b":1}`, true},
		{"escape order", argRule(testTool, pred("/a~01", ArgOpEq, `1`)), `{"a~1":1}`, true},
		{"array index in range", argRule(testTool, pred("/a/1", ArgOpEq, `2`)), `{"a":[1,2]}`, true},
		{"array index out of range", argRule(testTool, pred("/a/2", ArgOpEq, `2`)), `{"a":[1,2]}`, false},
		{"array leading zero", argRule(testTool, pred("/a/01", ArgOpEq, `2`)), `{"a":[1,2]}`, false},
		{"array non-digit token", argRule(testTool, pred("/a/x", ArgOpEq, `2`)), `{"a":[1,2]}`, false},
		{"array signed token", argRule(testTool, pred("/a/+1", ArgOpEq, `2`)), `{"a":[1,2]}`, false},
		{"digit key on object", argRule(testTool, pred("/a/0", ArgOpEq, `1`)), `{"a":{"0":1}}`, true},
		{"through a scalar", argRule(testTool, pred("/a/b", ArgOpEq, `1`)), `{"a":1}`, false},
		{"empty token key", argRule(testTool, pred("/", ArgOpEq, `1`)), `{"":1}`, true},
		{"all conditions needed", argRule(testTool, pred("/a", ArgOpEq, `1`), pred("/b", ArgOpEq, `2`)), `{"a":1,"b":3}`, false},
		{"all conditions hold", argRule(testTool, pred("/a", ArgOpEq, `1`), pred("/b", ArgOpEq, `2`)), `{"a":1,"b":2}`, true},
		{"absent arguments read as empty object", argRule(testTool, pred("/a", ArgOpEq, `1`)), ``, false},
		{"arguments not an object", argRule(testTool, pred("/a", ArgOpEq, `1`)), `[1]`, false},
		{"arguments null", argRule(testTool, pred("/a", ArgOpEq, `1`)), `null`, false},
		{"arguments malformed", argRule(testTool, pred("/a", ArgOpEq, `1`)), `{"a":`, false},
		{"repeated key", argRule(testTool, pred("/a", ArgOpEq, `1`)), `{"a":1,"a":1}`, false},
		{"repeated key nested", argRule(testTool, pred("/a", ArgOpEq, `1`)), `{"a":1,"b":{"c":1,"c":2}}`, false},
		{"case-folded key beside the path", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"repo":"org/a","Repo":"evil/x"}`, false},
		{"case-folded key first", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"REPO":"evil/x","repo":"org/a"}`, false},
		{"case-folded key on a nested path", argRule(testTool, pred("/a/b", ArgOpEq, `1`)), `{"a":{"b":1,"B":2}}`, false},
		{"case-different key off the path", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"repo":"org/a","Other":1,"other":2}`, true},
		{"only the folded key present", argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`)), `{"Repo":"org/a"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed, applied := EvalToolArgs([]ToolArgRule{tc.rule}, names, json.RawMessage(tc.args))
			if !applied {
				t.Fatal("the rule named the tool but did not apply")
			}
			if tc.pass != (failed == nil) {
				t.Fatalf("pass = %v, failed = %+v", tc.pass, failed)
			}
		})
	}
}

func TestEvalToolArgsAppliesByToolName(t *testing.T) {
	rules := []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `1`))}
	if failed, applied := EvalToolArgs(rules, []string{"mcp__github__other"}, json.RawMessage(`{}`)); failed != nil || applied {
		t.Errorf("another tool: failed %+v applied %v", failed, applied)
	}
	if failed, applied := EvalToolArgs(nil, []string{testTool}, json.RawMessage(`{}`)); failed != nil || applied {
		t.Errorf("no rules: failed %+v applied %v", failed, applied)
	}
	// Any spelling of the tool counts, so a harness's display name cannot step round a rule.
	failed, applied := EvalToolArgs(rules, []string{"mcp__github__create_issue", "mcp__github__create_issue_alt"}, json.RawMessage(`{"a":2}`))
	if failed == nil || !applied || failed.Tool != testTool || failed.Arg != "/a" || failed.Op != ArgOpEq {
		t.Errorf("a failing call: failed %+v applied %v", failed, applied)
	}
	// Every rule that names the tool must hold, in whichever list they sit.
	two := append(rules, argRule(testTool, pred("/b", ArgOpEq, `2`)))
	if failed, _ := EvalToolArgs(two, []string{testTool}, json.RawMessage(`{"a":1,"b":3}`)); failed == nil || failed.Arg != "/b" {
		t.Errorf("the second rule must also hold: %+v", failed)
	}
}

func TestArgFailureNamesNoValue(t *testing.T) {
	failed, _ := EvalToolArgs([]ToolArgRule{argRule(testTool, pred("/repo", ArgOpEq, `"org/a"`))}, []string{testTool}, json.RawMessage(`{"repo":"SECRET-VALUE"}`))
	if failed == nil {
		t.Fatal("expected a failure")
	}
	msg := failed.String()
	for _, want := range []string{testTool, "/repo", "eq"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "SECRET-VALUE") || strings.Contains(msg, "org/a") {
		t.Errorf("the refusal carries a value: %q", msg)
	}
}

func TestAppendToolArgRulesDedupesAndSorts(t *testing.T) {
	a := argRule("mcp__s__b", pred("/x", ArgOpEq, `1`))
	b := argRule("mcp__s__a", pred("/x", ArgOpIn, `["q", "r"]`))
	bSpaced := argRule("mcp__s__a", pred("/x", ArgOpIn, `["q","r"]`))
	bOrder := argRule("mcp__s__a", pred("/x", ArgOpIn, `["r","q"]`))
	forward := AppendToolArgRules([]ToolArgRule{a, b}, []ToolArgRule{bSpaced, bOrder})
	backward := AppendToolArgRules([]ToolArgRule{bOrder, bSpaced}, []ToolArgRule{b, a})
	if len(forward) != 3 {
		t.Fatalf("a value spelled with other whitespace is one rule; an `in` list in another order is another: %d rules", len(forward))
	}
	fj, _ := json.Marshal(forward)
	bj, _ := json.Marshal(backward)
	if string(fj) != string(bj) {
		t.Errorf("the result depends on operand order:\n%s\n%s", fj, bj)
	}
	if AppendToolArgRules() != nil || AppendToolArgRules(nil, []ToolArgRule{}) != nil {
		t.Error("no rule at all must be nil")
	}
	// Predicate order is kept: it is part of a rule's identity.
	p1, p2 := pred("/a", ArgOpEq, `1`), pred("/b", ArgOpEq, `2`)
	if got := AppendToolArgRules([]ToolArgRule{argRule(testTool, p1, p2)}, []ToolArgRule{argRule(testTool, p2, p1)}); len(got) != 2 {
		t.Errorf("rules with predicates in another order must both stay: %d", len(got))
	}
	// The result shares nothing with the operands.
	src := []ToolArgRule{a}
	out := AppendToolArgRules(src)
	out[0].When[0].Value[0] = '9'
	if string(src[0].When[0].Value) != "1" {
		t.Error("the result aliases an operand's value")
	}
}

func TestToolArgRulesWithin(t *testing.T) {
	r1 := argRule(testTool, pred("/a", ArgOpEq, `1`))
	r2 := argRule(testTool, pred("/b", ArgOpEq, `2`))
	for _, tc := range []struct {
		name string
		a, b []ToolArgRule
		want bool
	}{
		{"both none", nil, nil, true},
		{"b none", []ToolArgRule{r1}, nil, true},
		{"a with an extra rule", []ToolArgRule{r1, r2}, []ToolArgRule{r1}, true},
		{"a missing b's rule", []ToolArgRule{r1}, []ToolArgRule{r1, r2}, false},
		{"a none, b has one", nil, []ToolArgRule{r1}, false},
		{"same rule, another spelling", []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, ` 1.0 `))}, []ToolArgRule{r1}, true},
	} {
		if got := ToolArgRulesWithin(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestCloneToolArgRules(t *testing.T) {
	if CloneToolArgRules(nil) != nil {
		t.Error("nil stays nil")
	}
	src := []ToolArgRule{argRule(testTool, pred("/a", ArgOpEq, `1`))}
	cp := CloneToolArgRules(src)
	cp[0].When[0].Value[0] = '7'
	cp[0].When[0].Arg = "/z"
	if string(src[0].When[0].Value) != "1" || src[0].When[0].Arg != "/a" {
		t.Error("the clone aliases the source")
	}
	spec := RunPolicySpec{ToolArgRules: src}
	c2 := spec.Clone()
	c2.ToolArgRules[0].When[0].Value[0] = '8'
	if string(src[0].When[0].Value) != "1" {
		t.Error("RunPolicySpec.Clone aliases tool_arg_rules")
	}
}
