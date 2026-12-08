// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ToolArgRule refuses one MCP tool's call by its arguments (RunPolicySpec.ToolArgRules). Tool is one
// tool's exact name, mcp__<server>__<tool>; the call runs only when every predicate in When holds. A
// rule can only refuse: a call that passes is then decided by tool_rules as before.
type ToolArgRule struct {
	Tool string         `json:"tool"`
	When []ArgPredicate `json:"when"`
}

// ArgPredicate is one condition on a call's arguments: Arg is an RFC 6901 JSON pointer into the
// arguments object, Op the test and Value its operand (its type depends on Op).
type ArgPredicate struct {
	Arg   string          `json:"arg"`
	Op    ArgOp           `json:"op"`
	Value json.RawMessage `json:"value"`
}

// ArgOp is the closed set of tests a predicate can make.
type ArgOp string

const (
	// ArgOpEq: the argument equals a scalar and has its type.
	ArgOpEq ArgOp = "eq"
	// ArgOpIn: the argument equals one scalar of a list.
	ArgOpIn ArgOp = "in"
	// ArgOpPrefix: the argument is a string that starts with the value.
	ArgOpPrefix ArgOp = "prefix"
	// ArgOpMin: the argument is a number at least the value.
	ArgOpMin ArgOp = "min"
	// ArgOpMax: the argument is a number at most the value.
	ArgOpMax ArgOp = "max"
)

// The hostile-input ceilings on tool_arg_rules.
const (
	// MaxToolArgRules is the rules per policy, at write and after composition too.
	MaxToolArgRules = 64
	// MaxArgPredicates is the predicates in one rule's When.
	MaxArgPredicates = 8
	// MaxArgInValues is the scalars in an `in` list.
	MaxArgInValues = 64
	// MaxArgValueBytes is the encoded size of one predicate's value.
	MaxArgValueBytes = 1 << 10
	// MaxArgPointerBytes and MaxArgPointerTokens bound a JSON pointer.
	MaxArgPointerBytes  = 256
	MaxArgPointerTokens = 16
	// maxArgNumberBytes and maxArgExponent bound a number the evaluator compares exactly, so a hostile
	// literal such as 1e999999999 cannot make big.Rat build an enormous integer.
	maxArgNumberBytes = 1 << 10
	maxArgExponent    = 1000
)

// ArgFailure names the predicate a call failed: the tool, the pointer and the op, never the argument.
type ArgFailure struct {
	Tool string
	Arg  string
	Op   ArgOp
}

// String is the refusal text: it carries no argument value.
func (f ArgFailure) String() string {
	return fmt.Sprintf("tool_arg_rules: %s refused: argument %q does not meet its %q test", f.Tool, f.Arg, string(f.Op))
}

// ValidateToolArgRules is tool_arg_rules' structural check, shared by every door a policy enters through,
// by the composer's overlay check and by the proxy at start.
func ValidateToolArgRules(rules []ToolArgRule) error {
	if len(rules) > MaxToolArgRules {
		return fmt.Errorf("tool_arg_rules: at most %d rules, got %d", MaxToolArgRules, len(rules))
	}
	for i, r := range rules {
		if !(exactToolNameRE.MatchString(r.Tool) && mcpToolNameRE.MatchString(r.Tool)) {
			return fmt.Errorf("tool_arg_rules[%d].tool: %q must be one MCP tool's exact name, mcp__<server>__<tool>", i, r.Tool)
		}
		if len(r.When) == 0 || len(r.When) > MaxArgPredicates {
			return fmt.Errorf("tool_arg_rules[%d].when: needs 1 to %d conditions, got %d", i, MaxArgPredicates, len(r.When))
		}
		for j, p := range r.When {
			if err := validateArgPredicate(p); err != nil {
				return fmt.Errorf("tool_arg_rules[%d].when[%d]: %w", i, j, err)
			}
		}
	}
	return nil
}

func validateArgPredicate(p ArgPredicate) error {
	if _, err := ParseArgPointer(p.Arg); err != nil {
		return fmt.Errorf("arg: %w", err)
	}
	if len(p.Value) > MaxArgValueBytes {
		return fmt.Errorf("value: at most %d bytes", MaxArgValueBytes)
	}
	switch p.Op {
	case ArgOpEq:
		if _, err := argScalar(p.Value); err != nil {
			return fmt.Errorf("value: eq needs a JSON scalar: %w", err)
		}
	case ArgOpIn:
		var list []json.RawMessage
		if err := decodeOneValue(p.Value, &list); err != nil || list == nil {
			return errors.New("value: in needs a list of scalars")
		}
		if len(list) == 0 || len(list) > MaxArgInValues {
			return fmt.Errorf("value: in needs 1 to %d scalars, got %d", MaxArgInValues, len(list))
		}
		for _, raw := range list {
			if _, err := argScalar(raw); err != nil {
				return fmt.Errorf("value: in needs scalars: %w", err)
			}
		}
	case ArgOpPrefix:
		var s string
		if err := decodeOneValue(p.Value, &s); err != nil {
			return errors.New("value: prefix needs a string")
		}
	case ArgOpMin, ArgOpMax:
		n, err := argNumber(p.Value)
		if err != nil {
			return fmt.Errorf("value: %s needs a number: %w", p.Op, err)
		}
		if _, ok := argRat(string(n)); !ok {
			return fmt.Errorf("value: %s needs a finite number of a size the proxy can compare", p.Op)
		}
	default:
		return fmt.Errorf("op: %q is not one of eq, in, prefix, min, max", string(p.Op))
	}
	return nil
}

// decodeOneValue decodes raw as exactly one JSON value into v, keeping numbers as written.
func decodeOneValue(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the first JSON value")
	}
	return nil
}

// argScalar decodes one JSON scalar (string, number, bool or null): a list or object is refused, and a
// number too large to compare exactly is refused.
func argScalar(raw []byte) (any, error) {
	var v any
	if err := decodeOneValue(raw, &v); err != nil {
		return nil, err
	}
	switch t := v.(type) {
	case nil, bool, string:
		return v, nil
	case json.Number:
		if _, ok := argRat(string(t)); !ok {
			return nil, errors.New("a number too large to compare exactly")
		}
		return v, nil
	}
	return nil, errors.New("a list or object is not a scalar")
}

// argNumber decodes one JSON number as written; a string, even a numeric one, is not a number.
func argNumber(raw []byte) (json.Number, error) {
	var v any
	if err := decodeOneValue(raw, &v); err != nil {
		return "", err
	}
	n, ok := v.(json.Number)
	if !ok {
		return "", errors.New("not a JSON number")
	}
	return n, nil
}

// argRat is a JSON number's exact value, never through float64, so 9007199254740993 stays apart from
// 9007199254740992. A literal over maxArgNumberBytes or with an exponent past maxArgExponent is refused.
func argRat(lit string) (*big.Rat, bool) {
	if len(lit) == 0 || len(lit) > maxArgNumberBytes {
		return nil, false
	}
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		e, err := strconv.Atoi(lit[i+1:])
		if err != nil || e > maxArgExponent || e < -maxArgExponent {
			return nil, false
		}
	}
	r, ok := new(big.Rat).SetString(lit)
	return r, ok
}

// ParseArgPointer reads an RFC 6901 JSON pointer into its decoded tokens. It must start with "/", be at
// most MaxArgPointerBytes and MaxArgPointerTokens long, use only the escapes ~0 and ~1, and never name
// the array end ("-").
func ParseArgPointer(ptr string) ([]string, error) {
	if len(ptr) > MaxArgPointerBytes {
		return nil, fmt.Errorf("pointer is longer than %d bytes", MaxArgPointerBytes)
	}
	if !utf8.ValidString(ptr) {
		return nil, errors.New("pointer is not valid UTF-8")
	}
	if !strings.HasPrefix(ptr, "/") {
		return nil, errors.New(`pointer must start with "/"`)
	}
	raw := strings.Split(ptr[1:], "/")
	if len(raw) > MaxArgPointerTokens {
		return nil, fmt.Errorf("pointer has more than %d tokens", MaxArgPointerTokens)
	}
	tokens := make([]string, len(raw))
	for i, t := range raw {
		if t == "-" {
			return nil, errors.New(`pointer token "-" names no element`)
		}
		for j := 0; j < len(t); j++ {
			if t[j] == '~' && (j+1 == len(t) || t[j+1] != '0' && t[j+1] != '1') {
				return nil, errors.New(`pointer escapes are only "~0" and "~1"`)
			}
		}
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~")
	}
	return tokens, nil
}

// argRuleKey is a rule's normal form as a comparable key: the tool and the predicates in order, each value
// as canonical JSON, so the same rule spelled with other whitespace or number form is one rule.
func argRuleKey(r ToolArgRule) string {
	type pred struct {
		Arg   string `json:"arg"`
		Op    ArgOp  `json:"op"`
		Value string `json:"value"`
	}
	n := struct {
		Tool string `json:"tool"`
		When []pred `json:"when"`
	}{Tool: r.Tool, When: make([]pred, len(r.When))}
	for i, p := range r.When {
		v, err := CanonicalJSON(p.Value)
		if err != nil {
			v = p.Value
		}
		n.When[i] = pred{Arg: p.Arg, Op: p.Op, Value: string(v)}
	}
	b, _ := json.Marshal(n) // strings and slices only: Marshal cannot fail
	return string(b)
}

// AppendToolArgRules is the one way layers' argument rules combine (compose, clamp and the seal): every
// operand's rules appended unchanged, never merged, then de-duplicated and sorted by their normal form, so
// the result is the same whichever order the layers come in. No rule at all is nil.
func AppendToolArgRules(lists ...[]ToolArgRule) []ToolArgRule {
	type keyed struct {
		key  string
		rule ToolArgRule
	}
	seen := map[string]bool{}
	var all []keyed
	for _, l := range lists {
		for _, r := range l {
			k := argRuleKey(r)
			if seen[k] {
				continue
			}
			seen[k] = true
			all = append(all, keyed{k, cloneToolArgRule(r)})
		}
	}
	slices.SortFunc(all, func(a, b keyed) int { return strings.Compare(a.key, b.key) })
	var out []ToolArgRule
	for _, k := range all {
		out = append(out, k.rule)
	}
	return out
}

// ToolArgRulesWithin reports whether a is at least as narrow as b: every rule of b is also a rule of a.
// Extra rules in a only ever refuse more.
func ToolArgRulesWithin(a, b []ToolArgRule) bool {
	have := map[string]bool{}
	for _, r := range a {
		have[argRuleKey(r)] = true
	}
	for _, r := range b {
		if !have[argRuleKey(r)] {
			return false
		}
	}
	return true
}

func cloneToolArgRule(r ToolArgRule) ToolArgRule {
	out := ToolArgRule{Tool: r.Tool, When: slices.Clone(r.When)}
	for i := range out.When {
		out.When[i].Value = slices.Clone(r.When[i].Value)
	}
	return out
}

// CloneToolArgRules deep-copies a list of rules, keeping nil as nil.
func CloneToolArgRules(rules []ToolArgRule) []ToolArgRule {
	if rules == nil {
		return nil
	}
	out := make([]ToolArgRule, len(rules))
	for i, r := range rules {
		out[i] = cloneToolArgRule(r)
	}
	return out
}

// EvalToolArgs decides one call's arguments against the rules that name its tool. names are the spellings
// the call's tool goes by; a rule applies when its tool is one of them. applied reports whether any rule
// applied. A call that fails returns the first predicate it did not meet. The call is refused, never
// allowed, when its arguments are not exactly one JSON object (an absent or empty value reads as {}),
// repeat a key at any depth, lack a predicate's pointer, hold another type there, or hold, on the pointer's
// path, a key that matches a token only when case is ignored (a server that decodes keys without case could
// read that one instead).
func EvalToolArgs(rules []ToolArgRule, names []string, args json.RawMessage) (failed *ArgFailure, applied bool) {
	var hit []ToolArgRule
	for _, r := range rules {
		if slices.Contains(names, r.Tool) {
			hit = append(hit, r)
		}
	}
	if len(hit) == 0 {
		return nil, false
	}
	var doc any
	obj := false
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if canon, err := CanonicalJSON(args); err == nil {
		if err := decodeOneValue(canon, &doc); err == nil {
			_, obj = doc.(map[string]any)
		}
	}
	for _, r := range hit {
		for _, p := range r.When {
			if !obj || !predicateHolds(doc, p) {
				return &ArgFailure{Tool: r.Tool, Arg: p.Arg, Op: p.Op}, true
			}
		}
	}
	return nil, true
}

// predicateHolds is one predicate against the decoded arguments; anything unreadable does not hold.
func predicateHolds(doc any, p ArgPredicate) bool {
	toks, err := ParseArgPointer(p.Arg)
	if err != nil {
		return false
	}
	got, ok := resolveArg(doc, toks)
	if !ok {
		return false
	}
	switch p.Op {
	case ArgOpEq:
		want, err := argScalar(p.Value)
		return err == nil && scalarEqual(got, want)
	case ArgOpIn:
		var list []json.RawMessage
		if decodeOneValue(p.Value, &list) != nil {
			return false
		}
		for _, raw := range list {
			if want, err := argScalar(raw); err == nil && scalarEqual(got, want) {
				return true
			}
		}
		return false
	case ArgOpPrefix:
		var want string
		s, isStr := got.(string)
		return isStr && decodeOneValue(p.Value, &want) == nil && strings.HasPrefix(s, want)
	case ArgOpMin, ArgOpMax:
		n, isNum := got.(json.Number)
		want, err := argNumber(p.Value)
		if !isNum || err != nil {
			return false
		}
		a, okA := argRat(string(n))
		b, okB := argRat(string(want))
		if !okA || !okB {
			return false
		}
		if p.Op == ArgOpMin {
			return a.Cmp(b) >= 0
		}
		return a.Cmp(b) <= 0
	}
	return false
}

// resolveArg walks the pointer's tokens through the decoded arguments. An object key must match the
// token byte for byte and no other key may match it by case folding; an array token is digits with no
// leading zero and in range.
func resolveArg(doc any, toks []string) (any, bool) {
	cur := doc
	for _, t := range toks {
		switch c := cur.(type) {
		case map[string]any:
			for k := range c {
				if k != t && strings.EqualFold(k, t) {
					return nil, false
				}
			}
			v, ok := c[t]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i := arrayIndex(t)
			if i < 0 || i >= len(c) {
				return nil, false
			}
			cur = c[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// arrayIndex is an array token as an index: digits only, no leading zero, at most 9 of them; -1 otherwise.
func arrayIndex(t string) int {
	if t == "" || len(t) > 9 || len(t) > 1 && t[0] == '0' {
		return -1
	}
	n := 0
	for i := 0; i < len(t); i++ {
		if t[i] < '0' || t[i] > '9' {
			return -1
		}
		n = n*10 + int(t[i]-'0')
	}
	return n
}

// scalarEqual compares two decoded scalars: the same type and the same value, numbers by exact value.
func scalarEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		ra, okA := argRat(string(x))
		rb, okB := argRat(string(y))
		return okA && okB && ra.Cmp(rb) == 0
	}
	return false
}
