// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPolicyViewAttributesAgentRules: in the policy view, what an agent's rules took out of the run or denied is
// cause agent_rules, and the change names the harness whose rules made it; the person's walls, which meet first,
// keep what they changed, and an entry no record names stays launch's.
func TestPolicyViewAttributesAgentRules(t *testing.T) {
	ev := evidenceOf(func(e *auditEvidence) {
		e.walls = &wallsSourceRecord{Removed: map[string][]string{fieldAllowed: {"pypi.org"}}}
		e.agentRules = []agentRulesSourceRecord{
			{Harness: "claude-code", Version: 2, WallsSourceRecord: &wallsSourceRecord{
				Removed: map[string][]string{fieldAllowed: {"npm.example"}}, Added: map[string][]string{fieldDenied: {"pastebin.com"}}}},
			{Harness: "codex", Version: 1}, // inner walls only: no walls record
		}
	})
	base := pvSpec([]string{"api.anthropic.com", "pypi.org", "npm.example"}, nil)
	got := explainRunPolicy(&base, pvSpec([]string{"api.anthropic.com"}, func(sp *types.RunPolicySpec) { sp.DeniedDomains = []string{"pastebin.com"} }),
		ev, types.SiteConfig{}, types.AgentRun{})
	if c := pvChange(got, causeWalls, fieldAllowed); c == nil || !slices.Equal(c.Removed, []string{"pypi.org"}) {
		t.Errorf("walls allowed_domains change = %+v, want pypi.org alone (changes %+v)", c, got)
	}
	if c := pvChange(got, causeAgentRules, fieldAllowed); c == nil || !slices.Equal(c.Removed, []string{"npm.example"}) || c.Agent != "claude-code" || c.Unit != "" {
		t.Errorf("agent_rules allowed_domains change = %+v, want npm.example under claude-code (changes %+v)", c, got)
	}
	if c := pvChange(got, causeAgentRules, fieldDenied); c == nil || !slices.Equal(c.Added, []string{"pastebin.com"}) || c.Agent != "claude-code" {
		t.Errorf("agent_rules denied_domains change = %+v, want pastebin.com under claude-code (changes %+v)", c, got)
	}
	if pvChange(got, causeWalls, fieldDenied) != nil || pvChange(got, causeLaunch, fieldDenied) != nil {
		t.Errorf("the rules' deny was given to another cause: %+v", got)
	}
	if i, j := slices.IndexFunc(got, func(c runPolicyChange) bool { return c.Cause == causeWalls }),
		slices.IndexFunc(got, func(c runPolicyChange) bool { return c.Cause == causeAgentRules }); i < 0 || j < i {
		t.Errorf("agent_rules must list after walls: %+v", got)
	}
}
