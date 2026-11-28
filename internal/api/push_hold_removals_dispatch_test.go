// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPushHoldRemovalsFor_OnlyForReviewPaths: with the switch on (its default), a run's proxy config
// names push_hold_removals only when the run has review paths, so a runner that predates the setting is
// refused no other run. With the switch off no run names it.
func TestPushHoldRemovalsFor_OnlyForReviewPaths(t *testing.T) {
	review := &types.PushRulesSpec{RequireReviewPaths: []string{".github/workflows/**"}}
	denyOnly := &types.PushRulesSpec{DenyPaths: []string{"secrets/**"}}
	setWithReview := []types.PushRuleSet{{Rules: *review}}
	setDenyOnly := []types.PushRuleSet{{Rules: *denyOnly}}
	for _, tc := range []struct {
		name   string
		policy types.RunPolicySpec
		sets   []types.PushRuleSet
		want   bool
	}{
		{"no push rules", types.RunPolicySpec{}, nil, false},
		{"deny paths only", types.RunPolicySpec{PushRules: denyOnly}, nil, false},
		{"review paths in the policy", types.RunPolicySpec{PushRules: review}, nil, true},
		{"review paths in a rule set", types.RunPolicySpec{}, setWithReview, true},
		{"deny paths only in a rule set", types.RunPolicySpec{}, setDenyOnly, false},
	} {
		for _, on := range []bool{true, false} {
			name := tc.name + "/switch off"
			want := false
			if on {
				name, want = tc.name+"/switch on", tc.want
			}
			t.Run(name, func(t *testing.T) {
				got := pushHoldRemovalsFor(on, tc.policy, tc.sets)
				if got != want {
					t.Fatalf("pushHoldRemovalsFor = %v, want %v", got, want)
				}
				named := slices.Contains(runnerwire.ProxySettingsSet(runner.ProxyConfig{PushHoldRemovals: got}), runnerwire.ProxySettingPushHoldRemovals)
				if named != want {
					t.Fatalf("payload names push_hold_removals = %v, want %v", named, want)
				}
			})
		}
	}
}
