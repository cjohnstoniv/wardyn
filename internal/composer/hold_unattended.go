// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import "github.com/cjohnstoniv/wardyn/internal/types"

// clampHoldUnattended turns a proposal's push_rules.hold_unattended "hold" into "refuse" when the ceiling
// refuses it. It runs before clampPushRules' IsSet check, so a ceiling whose only push rule is the refusal still
// binds.
func clampHoldUnattended(out *types.RunPolicySpec, ceilingRefuses bool, warns []string) []string {
	if !ceilingRefuses || out.PushRules == nil || out.PushRules.HoldUnattended != types.HoldUnattendedHold {
		return warns
	}
	pr := *out.PushRules
	pr.HoldUnattended = types.HoldUnattendedRefuse
	out.PushRules = &pr
	return append(warns, "push_rules.hold_unattended refused by the operator's policy")
}
