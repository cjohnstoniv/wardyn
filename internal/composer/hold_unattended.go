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

// validateHoldUnattended refuses an overlay's push_rules.hold_unattended that is not "hold" or "refuse" (unset and
// "" pass): the meet would ignore it, so a mistyped value would save a rule that does nothing.
func (m *meeter) validateHoldUnattended(p *types.PushRulesOverlay) {
	if p == nil || p.HoldUnattended == nil {
		return
	}
	switch *p.HoldUnattended {
	case "", types.HoldUnattendedHold, types.HoldUnattendedRefuse:
		return
	}
	m.fail(ReasonOverlayInvalid, "push_rules.hold_unattended", "%q is not a value; want hold or refuse", *p.HoldUnattended)
}
