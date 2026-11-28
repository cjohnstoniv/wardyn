// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// push_rules.hold_unattended (#3926) is a loosening: "hold" lets an unattended
// run's review push wait for an approver instead of being refused. So every
// ceiling bounds it, in the order refuse < unset < hold.

func holdRules(v string) *types.PushRulesSpec {
	return &types.PushRulesSpec{RequireReviewPaths: []string{".github/**"}, HoldUnattended: v}
}

func TestLeqPush_HoldUnattended(t *testing.T) {
	// a is the row, b the column; want is Leq(a, b): a is no looser than b.
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"", "", true}, {"", "hold", true}, {"", "refuse", false},
		{"hold", "", false}, {"hold", "hold", true}, {"hold", "refuse", false},
		{"refuse", "", true}, {"refuse", "hold", true}, {"refuse", "refuse", true},
	} {
		t.Run(c.a+"_le_"+c.b, func(t *testing.T) {
			if got := leqPush(holdRules(c.a), holdRules(c.b)); got != c.want {
				t.Errorf("leqPush(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
			}
			t.Logf("leq(a=%q, b=%q) = %v", c.a, c.b, c.want)
		})
	}
	// Removing a ceiling's refusal is a widening even where nothing else is set.
	if leqPush(&types.PushRulesSpec{}, &types.PushRulesSpec{HoldUnattended: types.HoldUnattendedRefuse}) {
		t.Error("dropping a refuse-only ceiling's refusal was called a narrowing")
	}
}

func TestMeetPush_HoldUnattendedNarrowOnly(t *testing.T) {
	values := []string{"", types.HoldUnattendedHold, types.HoldUnattendedRefuse}
	for _, base := range values {
		for _, o := range values {
			var b Authority
			if base != "" {
				b.Ceiling.PushRules = &types.PushRulesSpec{HoldUnattended: base}
			}
			ov := overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{HoldUnattended: &o}})
			widens := base == types.HoldUnattendedRefuse && o == types.HoldUnattendedHold
			want := base
			if o == types.HoldUnattendedRefuse {
				want = types.HoldUnattendedRefuse
			}
			err := ValidateOverlay(b, ov)
			if widens {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "push_rules.hold_unattended")
			} else if err != nil {
				t.Errorf("base %q overlay %q: %v, want no widening", base, o, err)
			}
			got, _, applyErr := ApplyOverlay(b, ov)
			if applyErr != nil {
				t.Fatalf("base %q overlay %q: apply: %v", base, o, applyErr)
			}
			var have string
			if got.Ceiling.PushRules != nil {
				have = got.Ceiling.PushRules.HoldUnattended
			}
			if have != want {
				t.Errorf("base %q overlay %q: hold_unattended = %q, want %q", base, o, have, want)
			}
			t.Logf("meet(base=%q, overlay=%q) = %q widening=%v", base, o, have, widens)
		}
	}
}

func TestClampHoldUnattended_CeilingRefuses(t *testing.T) {
	values := []string{"", types.HoldUnattendedHold, types.HoldUnattendedRefuse}
	for _, ceil := range values {
		for _, prop := range values {
			ceiling := types.RunPolicySpec{PushRules: &types.PushRulesSpec{DenyPaths: []string{"secrets/**"}, HoldUnattended: ceil}}
			got, warns := Clamp(types.RunPolicySpec{PushRules: holdRules(prop)}, ceiling, types.GovernanceLimits{})
			want := prop
			if ceil == types.HoldUnattendedRefuse && prop == types.HoldUnattendedHold {
				want = types.HoldUnattendedRefuse
			}
			if got.PushRules == nil || got.PushRules.HoldUnattended != want {
				t.Errorf("ceiling %q proposal %q: push_rules = %+v, want hold_unattended %q", ceil, prop, got.PushRules, want)
			}
			warned := slices.Contains(warns, "push_rules.hold_unattended refused by the operator's policy")
			if warned != (want != prop) {
				t.Errorf("ceiling %q proposal %q: warns = %v", ceil, prop, warns)
			}
			t.Logf("clamp(ceiling=%q, proposal=%q) = %q", ceil, prop, want)
		}
	}
	t.Run("a ceiling whose only push rule is the refusal still binds", func(t *testing.T) {
		ceiling := types.RunPolicySpec{PushRules: &types.PushRulesSpec{HoldUnattended: types.HoldUnattendedRefuse}}
		proposal := types.RunPolicySpec{PushRules: holdRules(types.HoldUnattendedHold)}
		got, warns := Clamp(proposal, ceiling, types.GovernanceLimits{})
		if got.PushRules == nil || got.PushRules.HoldUnattended != types.HoldUnattendedRefuse ||
			!slices.Contains(warns, "push_rules.hold_unattended refused by the operator's policy") {
			t.Errorf("push_rules = %+v warns %v, want refuse with a warning", got.PushRules, warns)
		}
		if proposal.PushRules.HoldUnattended != types.HoldUnattendedHold {
			t.Error("the clamp wrote through to the proposal's push_rules")
		}
		if !slices.Equal(got.PushRules.RequireReviewPaths, []string{".github/**"}) {
			t.Errorf("the clamp dropped the proposal's review paths: %+v", got.PushRules)
		}
	})
}

func TestMeetPush_HoldUnattendedRefusesAnUnknownValue(t *testing.T) {
	for _, v := range []string{"", types.HoldUnattendedHold, types.HoldUnattendedRefuse, "maybe", "Hold"} {
		ov := overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{HoldUnattended: &v}})
		err := ValidateOverlay(Authority{}, ov)
		if v == "maybe" || v == "Hold" {
			wantOverlayErr(t, err, ReasonOverlayInvalid, "push_rules.hold_unattended")
			if _, _, applyErr := ApplyOverlay(Authority{}, ov); applyErr == nil {
				t.Errorf("overlay hold_unattended %q applied, want refused", v)
			}
			continue
		}
		if err != nil {
			t.Errorf("overlay hold_unattended %q: %v, want accepted", v, err)
		}
	}
}
