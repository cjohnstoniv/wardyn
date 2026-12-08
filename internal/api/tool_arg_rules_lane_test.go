// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func argRulesOnly() types.RunPolicySpec {
	return types.RunPolicySpec{ToolArgRules: []types.ToolArgRule{{
		Tool: "mcp__github__create_issue",
		When: []types.ArgPredicate{{Arg: "/repo", Op: types.ArgOpEq, Value: []byte(`"org/a"`)}},
	}}}
}

// Argument rules alone put a background run of a harness with a hold lane on the gated lane, so the tool gate
// checks tools of MCP servers inside the sandbox; an interactive run keeps its lane.
func TestToolArgRulesPutBackgroundRunOnGatedLane(t *testing.T) {
	req, spec := createRunRequest{Agent: claudeCodeHarness, Task: "t"}, argRulesOnly()
	(&Server{}).applyToolPosture(&req, &spec)
	if req.ToolApprovals != "hold" {
		t.Errorf("tool_approvals %q, want hold", req.ToolApprovals)
	}
	req, spec = createRunRequest{Agent: claudeCodeHarness, Interactive: true}, argRulesOnly()
	(&Server{}).applyToolPosture(&req, &spec)
	if req.ToolApprovals != "" || len(spec.ToolRules) != 0 {
		t.Errorf("interactive: tool_approvals %q rules %v", req.ToolApprovals, spec.ToolRules)
	}
}

// An unattended macOS VM run counts argument rules as a hold, so it is refused; interactive runs and
// policies without them are not.
func TestMacOSVMHoldsCountsToolArgRules(t *testing.T) {
	if !macOSVMHolds(createRunRequest{Agent: claudeCodeHarness, Task: "t"}, argRulesOnly()) {
		t.Error("macOSVMHolds ignores tool_arg_rules, though applyToolPosture routes them to the hold lane")
	}
	if macOSVMHolds(createRunRequest{Agent: claudeCodeHarness, Interactive: true}, argRulesOnly()) {
		t.Error("macOSVMHolds counts tool_arg_rules on an interactive run")
	}
	if macOSVMHolds(createRunRequest{Agent: claudeCodeHarness, Task: "t"}, types.RunPolicySpec{}) {
		t.Error("macOSVMHolds true with no rules")
	}
}
