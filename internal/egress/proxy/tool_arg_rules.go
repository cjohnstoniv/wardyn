// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The run's tool_arg_rules: a call to an MCP tool is refused when its arguments fail a rule that names the
// tool. The rules only refuse; a call that passes is decided by tool_rules as before. They are checked on
// the broker's wire (refuseBlockedCalls) and at the permission tool (decideByToolRules).

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// toolArgFailure is the first predicate a call to the tool, known by any of names, fails, or nil when it
// passes or no rule names it. args is the call's arguments object.
func (p *Policy) toolArgFailure(names []string, args json.RawMessage) *types.ArgFailure {
	if p == nil || len(p.toolArgRules) == 0 {
		return nil
	}
	failed, _ := types.EvalToolArgs(p.toolArgRules, names, args)
	return failed
}

// namesAnArgRule reports whether a rule names the tool under any of names.
func (p *Policy) namesAnArgRule(names []string) bool {
	return p != nil && slices.ContainsFunc(p.toolArgRules, func(r types.ToolArgRule) bool { return slices.Contains(names, r.Tool) })
}

// mcpCallArguments is the arguments member of a tools/call's params, `{}` when it has none. Params that
// cannot be read exactly (a repeated key at any depth, nesting over the canonical limit, anything but one
// object), or that spell the member with another letter case beside the exact one, read as null, which no
// predicate holds on: the call is refused rather than checked against a reading a server might not share.
func mcpCallArguments(params json.RawMessage) json.RawMessage {
	unreadable := json.RawMessage("null")
	canon, err := types.CanonicalJSON(params)
	if err != nil {
		return unreadable
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(canon, &members) != nil || members == nil {
		return unreadable
	}
	for k := range members {
		if k != "arguments" && strings.EqualFold(k, "arguments") {
			return unreadable
		}
	}
	if args, ok := members["arguments"]; ok {
		return args
	}
	return json.RawMessage("{}")
}

// refuseToolArgs answers a body carrying a tools/call whose arguments fail a tool_arg_rules rule, and
// reports whether it did. The whole body is refused, as refuseBlockedCalls refuses a batch with a blocked
// call, since part of a batch cannot be sent. The row and the answer name the tool, the pointer and the op,
// never the argument's value.
func (x *mcpExchange) refuseToolArgs(w http.ResponseWriter, msgs []mcpMessage, batch bool) bool {
	for _, m := range msgs {
		if m.tool == "" {
			continue
		}
		names := mcpToolNames(x.server.key, m.tool)
		if !x.p.policy.namesAnArgRule(names) {
			continue
		}
		if failed := x.p.policy.toolArgFailure(names, mcpCallArguments(m.params)); failed != nil {
			x.record(egress.Deny, ruleSourceMCPToolArgDeny, uuid.Nil, failed.String())
			answerMCPRefused(w, msgs, batch, failed.String())
			return true
		}
	}
	return false
}

// gateToolArgs refuses a call at the permission tool when a tool_arg_rules rule names it and its input
// fails the rule, and reports whether it did. The call is known by the name the harness shows and, when the
// tool is one of an attached server's and its raw name can be settled, by each spelling of the raw name
// (mcpToolNames), as gateApproveEach finds it.
func (p *Proxy) gateToolArgs(w http.ResponseWriter, r *http.Request, tool string, input json.RawMessage) bool {
	if p.policy == nil || len(p.policy.toolArgRules) == 0 {
		return false
	}
	names := []string{tool}
	if server, shown, ok := splitMCPTool(tool); ok {
		if srv := p.mcp.server(server); srv != nil {
			if raw, ok := p.mcp.calls.rawTool(srv.key, shown); ok {
				for _, n := range mcpToolNames(srv.key, raw) {
					if !slices.Contains(names, n) {
						names = append(names, n)
					}
				}
			}
		}
	}
	failed := p.policy.toolArgFailure(names, bytes.TrimSpace(input))
	if failed == nil {
		return false
	}
	p.emitToolDecision(r, egress.Deny, ruleSourceToolArgDeny, tool, failed.Tool)
	writeToolDecision(w, "DENIED")
	return true
}
