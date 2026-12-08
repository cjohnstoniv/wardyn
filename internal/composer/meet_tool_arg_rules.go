// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import "github.com/cjohnstoniv/wardyn/internal/types"

// meetToolArgRules appends the overlay's argument rules to the base's (types.AppendToolArgRules): a rule
// only ever refuses more, so nothing is a widening, and no rule is merged across layers. A malformed rule
// is refused as validatePresence refuses its fields; more rules than a policy may hold has no
// representable result.
func (m *meeter) meetToolArgRules(o *[]types.ToolArgRule) {
	if o == nil {
		return
	}
	if err := types.ValidateToolArgRules(*o); err != nil {
		m.fail(ReasonOverlayInvalid, "tool_arg_rules", "%v", err)
		return
	}
	c := &m.out.Ceiling
	c.ToolArgRules = types.AppendToolArgRules(c.ToolArgRules, *o)
	if len(c.ToolArgRules) > types.MaxToolArgRules {
		m.fail(ReasonOverlayUnsatisfiable, "tool_arg_rules", "%d rules after composition, at most %d", len(c.ToolArgRules), types.MaxToolArgRules)
	}
}
