// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRestrictionAuthoredLimitsCompareAsWritten: a replacement that drops or loosens a push, first-use,
// hold-time or hold-count limit the old restriction authored is not at least as strict, and its held review
// names that field; an equal or stricter one applies directly. Present values compare by their runtime
// meaning (0 is 30 seconds and 16 holds), and an absent limit is never read as a default.
func TestRestrictionAuthoredLimitsCompareAsWritten(t *testing.T) {
	deny, review, wait := types.FirstUseAlwaysDeny, types.FirstUseDenyWithReview, types.FirstUseWaitForReview
	for _, c := range []struct {
		name      string
		old, next types.RestrictionSpec
		widens    string // "" when the replacement applies directly
	}{
		{name: "push: false to absent", old: types.RestrictionSpec{GitPushAnyBranch: ptr(false)}, widens: "git_push_any_branch"},
		{name: "push: absent to false", next: types.RestrictionSpec{GitPushAnyBranch: ptr(false)}},
		{name: "push: false to false", old: types.RestrictionSpec{GitPushAnyBranch: ptr(false)}, next: types.RestrictionSpec{GitPushAnyBranch: ptr(false)}},
		{name: "push: absent to absent"},
		{name: "first use: denial removed", old: types.RestrictionSpec{FirstUseApproval: &deny}, widens: "first_use_approval"},
		{name: "first use: denial to a review", old: types.RestrictionSpec{FirstUseApproval: &deny}, next: types.RestrictionSpec{FirstUseApproval: &review},
			widens: "first_use_approval"},
		{name: "first use: review to wait", old: types.RestrictionSpec{FirstUseApproval: &review}, next: types.RestrictionSpec{FirstUseApproval: &wait},
			widens: "first_use_approval"},
		{name: "first use: review to denial", old: types.RestrictionSpec{FirstUseApproval: &review}, next: types.RestrictionSpec{FirstUseApproval: &deny}},
		{name: "first use: absent to wait", next: types.RestrictionSpec{FirstUseApproval: &wait}},
		{name: "first use: denial kept", old: types.RestrictionSpec{FirstUseApproval: &deny}, next: types.RestrictionSpec{FirstUseApproval: &deny}},
		{name: "hold time: 60 removed", old: types.RestrictionSpec{FirstUseHoldSeconds: ptr(60)}, widens: "first_use_hold_seconds"},
		{name: "hold time: 60 to 120", old: types.RestrictionSpec{FirstUseHoldSeconds: ptr(60)}, next: types.RestrictionSpec{FirstUseHoldSeconds: ptr(120)},
			widens: "first_use_hold_seconds"},
		{name: "hold time: 20 to explicit 0 (30)", old: types.RestrictionSpec{FirstUseHoldSeconds: ptr(20)}, next: types.RestrictionSpec{FirstUseHoldSeconds: ptr(0)},
			widens: "first_use_hold_seconds"},
		{name: "hold time: 60 to explicit 0 (30)", old: types.RestrictionSpec{FirstUseHoldSeconds: ptr(60)}, next: types.RestrictionSpec{FirstUseHoldSeconds: ptr(0)}},
		{name: "hold time: explicit 0 to 30", old: types.RestrictionSpec{FirstUseHoldSeconds: ptr(0)}, next: types.RestrictionSpec{FirstUseHoldSeconds: ptr(30)}},
		{name: "hold time: absent to 600", next: types.RestrictionSpec{FirstUseHoldSeconds: ptr(600)}},
		{name: "hold count: 8 removed", old: types.RestrictionSpec{MaxHolds: ptr(8)}, widens: "max_holds"},
		{name: "hold count: 8 to explicit 0 (16)", old: types.RestrictionSpec{MaxHolds: ptr(8)}, next: types.RestrictionSpec{MaxHolds: ptr(0)}, widens: "max_holds"},
		{name: "hold count: 8 to 32", old: types.RestrictionSpec{MaxHolds: ptr(8)}, next: types.RestrictionSpec{MaxHolds: ptr(32)}, widens: "max_holds"},
		{name: "hold count: 32 to explicit 0 (16)", old: types.RestrictionSpec{MaxHolds: ptr(32)}, next: types.RestrictionSpec{MaxHolds: ptr(0)}},
		{name: "hold count: 16 to explicit 0", old: types.RestrictionSpec{MaxHolds: ptr(16)}, next: types.RestrictionSpec{MaxHolds: ptr(0)}},
		{name: "hold count: absent to explicit 0", next: types.RestrictionSpec{MaxHolds: ptr(0)}},
		{name: "all four tightened", next: types.RestrictionSpec{GitPushAnyBranch: ptr(false), FirstUseApproval: &deny, FirstUseHoldSeconds: ptr(10), MaxHolds: ptr(2)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			contact := &policyref.Contact{Owner: "platform"}
			members := []types.RestrictionMember{userMember("sub-al")}
			old := types.Restriction{Spec: c.old, Contact: contact, Members: members}
			next := types.RestrictionWrite{Spec: c.next, Contact: contact, Members: members}
			if got := restrictionAtLeastAsStrict(old, next); got != (c.widens == "") {
				t.Fatalf("restrictionAtLeastAsStrict = %v, want %v", got, c.widens == "")
			}
			got := restrictionHeldReview(false, old, next)
			if c.widens == "" {
				if got != nil {
					t.Errorf("review = %+v, want none (it applies directly)", got)
				}
				return
			}
			if got == nil || got.Verdict != verdictWidens ||
				!slices.ContainsFunc(got.Widens, func(w composer.Widening) bool { return w.Field == c.widens }) {
				t.Errorf("review = %+v, want widens naming %s", got, c.widens)
			}
		})
	}
}

// TestRestrictionPushAnyBranchTrueRefused: a restriction only turns push confinement on, so a true
// git_push_any_branch is refused at write.
func TestRestrictionPushAnyBranchTrueRefused(t *testing.T) {
	b := types.RestrictionWrite{Name: "al-true", Spec: types.RestrictionSpec{GitPushAnyBranch: ptr(true)}}
	if err := validateRestriction(&b); err == nil || !strings.Contains(err.Error(), "git_push_any_branch") {
		t.Errorf("validateRestriction = %v, want git_push_any_branch refused", err)
	}
}
