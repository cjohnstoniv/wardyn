// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// What the final seal tightens in data_out, recording and push rules is a change of the policy view, each
// the only difference between the starting and the served policy, and the walls that narrowed it are named.
func TestExplainRunPolicy_SealControlsAreChanges(t *testing.T) {
	for _, tc := range []struct {
		name           string
		base, resolved func(*types.RunPolicySpec)
		field          string
		added, removed []string
	}{
		{"a stricter data_out", nil, func(s *types.RunPolicySpec) { s.DataOut = types.TransferBlocked }, fieldDataOut, []string{"blocked"}, nil},
		{"a higher recording level",
			func(s *types.RunPolicySpec) { s.Recording = types.RecordingTerminal },
			func(s *types.RunPolicySpec) { s.Recording = types.RecordingScreenActions },
			fieldRecording, []string{"screen_actions"}, []string{"terminal"}},
		{"a new push refusal", nil, func(s *types.RunPolicySpec) { s.PushRules = &types.PushRulesSpec{DenyAll: true} }, fieldPushRules, []string{pushRulesDenyAll}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, resolved := pvSpec(nil, tc.base), pvSpec(nil, tc.resolved)
			got := explainRunPolicy(ptr(base), resolved, evidenceOf(nil), types.SiteConfig{}, types.AgentRun{})
			if len(got) != 1 || got[0].Field != tc.field || !slices.Equal(got[0].Added, tc.added) || !slices.Equal(got[0].Removed, tc.removed) {
				t.Fatalf("changes = %+v, want one change of %s adding %v and removing %v", got, tc.field, tc.added, tc.removed)
			}
			walls := evidenceOf(func(ev *auditEvidence) { ev.walls = &wallsSourceRecord{Narrowed: []string{tc.field}} })
			if got := explainRunPolicy(ptr(base), resolved, walls, types.SiteConfig{}, types.AgentRun{}); len(got) != 1 || got[0].Cause != causeWalls {
				t.Errorf("with the walls' record naming %s the changes are %+v, want cause %s", tc.field, got, causeWalls)
			}
			if slices.ContainsFunc(specEntries(resolved), func(e specEntry) bool { return e.field == tc.field }) {
				t.Errorf("the fold's provenance rows hold %s, which only the explainer lists", tc.field)
			}
		})
	}
}

// sealKnobsNotExplained are the knobs sealPolicy decides that the policy view does not list, each with the
// reason. None is left out today; a knob added to the seal is either a field of policyFieldOrder or named here.
var sealKnobsNotExplained = map[string]string{}

// Every knob the final seal can narrow is a field the policy view explains, or is named as left out.
func TestEverySealKnobIsExplained(t *testing.T) {
	src, err := os.ReadFile("run_policy_seal.go")
	if err != nil {
		t.Fatal(err)
	}
	knobs := regexp.MustCompile(`sealDecision\{"([a-z_.]+)"`).FindAllSubmatch(src, -1)
	if len(knobs) < 9 {
		t.Fatalf("found %d seal decisions in run_policy_seal.go, want the nine the seal makes", len(knobs))
	}
	for _, m := range knobs {
		knob := string(m[1])
		if _, left := sealKnobsNotExplained[knob]; !slices.Contains(policyFieldOrder, knob) && !left {
			t.Errorf("the seal narrows %q, which is neither a field of policyFieldOrder nor named in sealKnobsNotExplained", knob)
		}
	}
}
