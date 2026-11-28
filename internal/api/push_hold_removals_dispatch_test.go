// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pushHoldCases is every combination of where a run's push rules sit and whether they hold a review path:
// the run-wide policy block (none, deny only, review) beside the per-entry sets (none, deny only, review).
// The run has review paths when its policy block does, or, beside sets, when any set does.
var pushHoldCases = []struct {
	name   string
	policy types.RunPolicySpec
	sets   []types.PushRuleSet
	want   bool
}{
	{"no policy rules, no sets", types.RunPolicySpec{}, nil, false},
	{"no policy rules, deny-only sets", types.RunPolicySpec{}, pushSets(denyOnlyRules), false},
	{"no policy rules, review sets", types.RunPolicySpec{}, pushSets(reviewRules), true},
	{"deny-only policy rules, no sets", types.RunPolicySpec{PushRules: &denyOnlyRules}, nil, false},
	{"deny-only policy rules, deny-only sets", types.RunPolicySpec{PushRules: &denyOnlyRules}, pushSets(denyOnlyRules), false},
	{"deny-only policy rules, review sets", types.RunPolicySpec{PushRules: &denyOnlyRules}, pushSets(reviewRules), true},
	{"review policy rules, no sets", types.RunPolicySpec{PushRules: &reviewRules}, nil, true},
	{"review policy rules, deny-only sets", types.RunPolicySpec{PushRules: &reviewRules}, pushSets(denyOnlyRules), true},
	{"review policy rules, review sets", types.RunPolicySpec{PushRules: &reviewRules}, pushSets(reviewRules), true},
}

var (
	reviewRules   = types.PushRulesSpec{RequireReviewPaths: []string{".github/workflows/**"}}
	denyOnlyRules = types.PushRulesSpec{DenyPaths: []string{"secrets/**"}}
)

func pushSets(r types.PushRulesSpec) []types.PushRuleSet {
	return []types.PushRuleSet{{Provider: "github", Host: "github.com", Org: "acme", Rules: r}}
}

// TestPushHoldRemovalsFor_OnlyForReviewPaths: with the switch on (its default), a run's proxy config
// names push_hold_removals only when the run has review paths, so a runner that predates the setting is
// refused no other run. With the switch off no run names it.
func TestPushHoldRemovalsFor_OnlyForReviewPaths(t *testing.T) {
	for _, tc := range pushHoldCases {
		for _, on := range []bool{true, false} {
			want := on && tc.want
			t.Run(tc.name+"/"+onOffName(on), func(t *testing.T) {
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

func onOffName(on bool) string {
	if on {
		return "switch on"
	}
	return "switch off"
}

// TestDispatchCarriesPushHoldRemovalsOnlyWithReviewPaths: the real dispatch writes push_hold_removals into the
// run's proxy config exactly as pushHoldRemovalsFor says, so a run without review paths names no setting.
func TestDispatchCarriesPushHoldRemovalsOnlyWithReviewPaths(t *testing.T) {
	for _, tc := range pushHoldCases {
		for _, on := range []bool{true, false} {
			want := on && tc.want
			t.Run(tc.name+"/"+onOffName(on), func(t *testing.T) {
				fr := &fakeRunner{}
				srv, _, _, run := dispatchTeardownFixture(t, fr, types.RunPending)
				srv.cfg.PushHoldRemovals = on
				run.Task = ""
				srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{Operator: true}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
					RunToken: "run-token", Image: "wardyn/claude-code:latest", Policy: tc.policy, PushRuleSets: tc.sets,
				})
				if fr.createCalls != 1 {
					t.Fatalf("createCalls = %d, want the run dispatched", fr.createCalls)
				}
				pc := fr.lastSpec.ProxyConfig
				if pc.PushHoldRemovals != want {
					t.Fatalf("PushHoldRemovals = %v, want %v", pc.PushHoldRemovals, want)
				}
				if named := slices.Contains(runnerwire.ProxySettingsSet(pc), runnerwire.ProxySettingPushHoldRemovals); named != want {
					t.Fatalf("the run names push_hold_removals = %v, want %v", named, want)
				}
			})
		}
	}
}

// TestRaiseRevivedPushHoldRemovals: a revived config gains the setting when the switch is on and it has review
// paths in the run-wide block, the base beside sets, or a set; it never loses it, and gains it with the switch off
// or without review paths.
func TestRaiseRevivedPushHoldRemovals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    proxy.Config
		stored bool
		on     bool
		want   bool
	}{
		{"nothing set", proxy.Config{}, false, true, false},
		{"run-wide review paths", proxy.Config{Policy: types.RunPolicySpec{PushRules: &reviewRules}}, false, true, true},
		{"run-wide review paths, switch off", proxy.Config{Policy: types.RunPolicySpec{PushRules: &reviewRules}}, false, false, false},
		{"only the base has review paths", proxy.Config{PushRuleBase: &reviewRules, PushRuleSets: pushSets(denyOnlyRules)}, false, true, true},
		{"only a set has review paths", proxy.Config{PushRuleBase: &denyOnlyRules, PushRuleSets: pushSets(reviewRules)}, false, true, true},
		{"deny-only base and set", proxy.Config{PushRuleBase: &denyOnlyRules, PushRuleSets: pushSets(denyOnlyRules)}, false, true, false},
		{"already on, no review paths, switch off", proxy.Config{}, true, false, true},
		{"already on, no review paths, switch on", proxy.Config{}, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.PushHoldRemovals = tc.stored
			raiseRevivedPushHoldRemovals(tc.on, &cfg)
			if cfg.PushHoldRemovals != tc.want {
				t.Fatalf("PushHoldRemovals = %v, want %v", cfg.PushHoldRemovals, tc.want)
			}
		})
	}
}

// TestReviveRun_RestrictionAddingReviewPathsRaisesPushHoldRemovals: the real revive of a run stored without the
// setting, under a restriction that adds review paths, hands the new proxy the setting when the switch is on and
// not when it is off. A restriction with no review paths leaves it off. The stored shape is the run-wide block
// (plain) and the per-entry form (sets and a base).
func TestReviveRun_RestrictionAddingReviewPathsRaisesPushHoldRemovals(t *testing.T) {
	review, deny := []string{".github/workflows/**"}, []string{"ci/**"}
	for _, shape := range []string{"plain", "per-entry"} {
		for _, tc := range []struct {
			name    string
			overlay types.PushRulesOverlay
			on      bool
			want    bool
		}{
			{"adds review paths, switch on", types.PushRulesOverlay{RequireReviewPaths: &review}, true, true},
			{"adds review paths, switch off", types.PushRulesOverlay{RequireReviewPaths: &review}, false, false},
			{"adds deny paths only, switch on", types.PushRulesOverlay{DenyPaths: &deny}, true, false},
		} {
			t.Run(shape+"/"+tc.name, func(t *testing.T) {
				f := newReviveFixture(t)
				f.srv.cfg.PushHoldRemovals = tc.on
				r := types.Restriction{ID: uuid.New(), Name: "locked", Spec: types.RestrictionSpec{PushRules: &tc.overlay}}
				f.srv.cfg.Store = &restrictedReviveStore{reviveStore: f.rs, list: []types.Restriction{r}}
				var stored proxy.Config
				if err := json.Unmarshal(f.rs.cfg, &stored); err != nil {
					t.Fatal(err)
				}
				if stored.PushHoldRemovals {
					t.Fatal("the fixture's stored config already holds removals; the test no longer pins the defect")
				}
				if shape == "per-entry" {
					per := perEntryConfig(t)
					stored.PushRuleSets, stored.PushRuleBase = per.PushRuleSets, per.PushRuleBase
				}
				f.rs.cfg = []byte(jsonOf(t, &stored))
				if code := f.revive(t); code != http.StatusOK {
					t.Fatalf("revive: code %d, want 200", code)
				}
				if got := f.newConfig(t).PushHoldRemovals; got != tc.want {
					t.Fatalf("revived PushHoldRemovals = %v, want %v", got, tc.want)
				}
			})
		}
	}
}
