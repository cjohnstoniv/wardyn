// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// exactScope is an approve_each hold's scope as a proxy writes it, carrying its true exact key.
func exactScope() types.HostCallScope {
	const empty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	sc := types.HostCallScope{Host: "api.example.com", Method: "POST", Path: "/v1/items", HoldSeconds: 90,
		Exact: &types.HostExactCall{Scheme: "https", Port: 443, Instance: strings.Repeat("ab", 16),
			QuerySHA256: empty, ContentTypeSHA256: empty, BodySHA256: empty}}
	sc.CallSHA256 = sc.ComputeKey()
	return sc
}

// exactScopeMap is exactScope as JSON after edit changed its top-level and exact objects.
func exactScopeMap(t *testing.T, edit func(top, exact map[string]any)) string {
	t.Helper()
	raw, err := json.Marshal(exactScope())
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	edit(top, top["exact"].(map[string]any))
	b, _ := json.Marshal(top)
	return string(b)
}

// A well-formed exact raise is accepted and stored as validated; each forgery is a 400 with an auth.fail row.
func TestHostCallExactScopeRaise(t *testing.T) {
	good := exactScopeMap(t, func(_, _ map[string]any) {})
	h := newHarness(t)
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", h.mintRunToken(t, uuid.New()),
		`{"kind":"tool_call","requested_scope":`+good+`}`)
	if w.Code != http.StatusCreated || len(h.approvals.requested) != 1 {
		t.Fatalf("status %d body %s, %d rows; want 201 and one row", w.Code, w.Body.String(), len(h.approvals.requested))
	}
	var stored types.HostCallScope
	if err := json.Unmarshal(h.approvals.requested[0].RequestedScope, &stored); err != nil || stored.Exact == nil || *stored.Exact != *exactScope().Exact {
		t.Fatalf("stored scope %s lost its exact object (%v)", h.approvals.requested[0].RequestedScope, err)
	}

	v1 := types.HostCallScope{Host: "api.example.com", Method: "POST", Path: "/v1/items"}
	v1.CallSHA256 = v1.ComputeKey()
	for name, scope := range map[string]string{
		"exact with the v1 hash": exactScopeMap(t, func(top, _ map[string]any) { top["call_sha256"] = v1.CallSHA256 }),
		"v1 scope with an exact key": exactScopeMap(t, func(top, _ map[string]any) {
			top["call_sha256"] = v1.CallSHA256
			top["exact"] = map[string]any{}
		}),
		"missing inner key":     exactScopeMap(t, func(_, ex map[string]any) { delete(ex, "body_bytes") }),
		"unknown inner key":     exactScopeMap(t, func(_, ex map[string]any) { ex["extra"] = 1 }),
		"null count member":     exactScopeMap(t, func(_, ex map[string]any) { ex["body_bytes"] = nil }),
		"null text member":      exactScopeMap(t, func(_, ex map[string]any) { ex["content_encoding"] = nil }),
		"null port":             exactScopeMap(t, func(_, ex map[string]any) { ex["port"] = nil }),
		"missing digest":        exactScopeMap(t, func(top, _ map[string]any) { delete(top, "call_sha256") }),
		"another body":          exactScopeMap(t, func(_, ex map[string]any) { ex["body_bytes"] = 3 }),
		"null exact":            exactScopeMap(t, func(top, _ map[string]any) { top["exact"] = nil }),
		"exact not an object":   exactScopeMap(t, func(top, _ map[string]any) { top["exact"] = "x" }),
		"case variant inner":    strings.Replace(good, `"scheme"`, `"Scheme"`, 1),
		"repeated inner key":    strings.Replace(good, `"scheme":"https"`, `"scheme":"https","scheme":"http"`, 1),
		"repeated exact object": strings.Replace(good, `"exact":`, `"exact":{},"exact":`, 1),
	} {
		t.Run(name, func(t *testing.T) { raiseMCPRefused(t, types.ApprovalToolCall, scope, "host_call_scope_invalid") })
	}
}

// hostCallScopeKeysExact accepts the exact key only with all eleven inner keys.
func TestHostCallScopeKeysExactValueTable(t *testing.T) {
	for name, tc := range map[string]struct {
		scope string
		want  bool
	}{
		"exact, eleven keys":    {exactScopeMap(t, func(_, _ map[string]any) {}), true},
		"no exact":              {`{"host":"a","method":"GET","path":"/","call_sha256":"x"}`, true},
		"exact missing a key":   {exactScopeMap(t, func(_, ex map[string]any) { delete(ex, "instance") }), false},
		"exact with a stranger": {exactScopeMap(t, func(_, ex map[string]any) { ex["x"] = 1 }), false},
		"exact null":            {`{"host":"a","exact":null}`, false},
		"accepts_once":          {`{"host":"a","accepts_once":true}`, false},
	} {
		if got := hostCallScopeKeysExact(json.RawMessage(tc.scope)); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// An exact row stores once for no scope or once; run, until and always are 400 with the exact-row text. An
// ordinary hold's rule is unchanged.
func TestHostCallExactDecisionRule(t *testing.T) {
	raw, _ := json.Marshal(exactScope())
	exact := types.ApprovalRequest{Kind: types.ApprovalToolCall, RequestedScope: raw}
	for _, tc := range []struct {
		scope types.ApprovalScope
		want  types.ApprovalScope
		ok    bool
	}{
		{"", types.ScopeOnce, true},
		{types.ScopeOnce, types.ScopeOnce, true},
		{types.ScopeRun, types.ScopeRun, false},
		{types.ScopeUntil, types.ScopeUntil, false},
		{types.ScopeAlways, types.ScopeAlways, false},
	} {
		w := httptest.NewRecorder()
		got, isHost, ok := hostCallDecisionRule(w, exact, tc.scope)
		if !isHost || ok != tc.ok || got != tc.want {
			t.Errorf("scope %q: got (%q, %v, %v), want (%q, true, %v)", tc.scope, got, isHost, ok, tc.want, tc.ok)
		}
		if !tc.ok && (w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "decision_scope_invalid_for_kind") ||
			!strings.Contains(w.Body.String(), "approved once")) {
			t.Errorf("scope %q: refusal %d %s", tc.scope, w.Code, w.Body.String())
		}
	}
	ordinary := exactScope()
	ordinary.Exact = nil
	ordinary.CallSHA256 = ordinary.ComputeKey()
	raw, _ = json.Marshal(ordinary)
	w := httptest.NewRecorder()
	if got, _, ok := hostCallDecisionRule(w, types.ApprovalRequest{Kind: types.ApprovalToolCall, RequestedScope: raw}, ""); !ok || got != types.ScopeRun {
		t.Errorf("ordinary hold, no scope: (%q, %v), want run", got, ok)
	}
}

// An approve_each host rule is denied by the MCP seal as a hold is: the MCP proxy may not raise either, and
// the rewrite counts it.
func TestMCPPolicyFinishDeniesApproveEach(t *testing.T) {
	spec := types.RunPolicySpec{HostRules: []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: "x.test", Effect: types.HostRuleApproveEach},
		{Host: "y.test", Effect: types.HostRuleHold},
		{Host: "z.test", Effect: types.HostRuleAllow},
	}}}}
	if n := mcpPolicyFinish(&spec, nil, nil); n != 2 {
		t.Errorf("rewrote %d rules, want 2", n)
	}
	got := hostRuleEffects(spec.HostRules)
	if got["x.test"] != types.HostRuleDeny || got["y.test"] != types.HostRuleDeny || got["z.test"] != types.HostRuleAllow {
		t.Errorf("effects %v, want x and y deny, z allow", got)
	}
}

// An unrelated MCP tool scope is not routed to the host call check by the exact marker's rule.
func TestHostCallExactRoutingLeavesMCPScopesAlone(t *testing.T) {
	h := newHarness(t)
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", h.mintRunToken(t, uuid.New()),
		`{"kind":"tool_call","requested_scope":`+string(mcpCallScopeJSON(t, "jira", "delete_issue", `{"id":1}`))+`}`)
	if w.Code != http.StatusCreated || len(h.approvals.requested) != 1 {
		t.Fatalf("status %d body %s, %d rows; want 201 and one row", w.Code, w.Body.String(), len(h.approvals.requested))
	}
}
