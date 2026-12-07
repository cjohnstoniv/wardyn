// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A revive re-derives the unattended marker as dispatch does: a task run whose restriction added review paths becomes
// unattended, wherever the paths are carried; an interactive run, a run with no review paths and a run already
// marked are left as they were.
func TestRaiseRevivedUnattended(t *testing.T) {
	review := &types.PushRulesSpec{RequireReviewPaths: []string{"infra/**"}}
	for _, tc := range []struct {
		name        string
		interactive bool
		cfg         proxy.Config
		want        bool
	}{
		{"a task run that gained review paths", false, proxy.Config{Policy: types.RunPolicySpec{PushRules: review}}, true},
		{"review paths in the base beside entry sets", false, proxy.Config{PushRuleBase: review, PushRuleSets: []types.PushRuleSet{{}}}, true},
		{"review paths in one entry's set", false, proxy.Config{PushRuleSets: []types.PushRuleSet{{Rules: types.PushRulesSpec{RequireReviewPaths: []string{"a/**"}}}}}, true},
		{"a task run with no review paths", false, proxy.Config{}, false},
		{"an interactive run that gained review paths", true, proxy.Config{Policy: types.RunPolicySpec{PushRules: review}}, false},
		{"a run already marked is never lowered", false, proxy.Config{Unattended: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			raiseRevivedUnattended(types.AgentRun{Interactive: tc.interactive}, &cfg)
			if cfg.Unattended != tc.want {
				t.Errorf("Unattended = %v, want %v", cfg.Unattended, tc.want)
			}
		})
	}
}
