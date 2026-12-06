// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
)

// DestCategoryAppleSystemService is the dest_category of a macOS VM run's refusal of a request to one of Apple's
// background service hosts (deploy/macos-guest/boot-hosts.json).
const DestCategoryAppleSystemService = "apple_system_service"

// DestCategoryFields adds dest_category to an egress audit row's data: DestCategoryAppleSystemService on a deny the
// host list itself decided (RuleSourcePolicyDenied or RuleSourceDefaultDeny, so a host no allowed domain covers) of
// a request to a host on systemHosts, matched exactly. systemHosts is a macOS VM run's boot hosts and nil for
// every other run. It names the destination, never who asked: a task's own request to a listed host is tagged the
// same. Every other row, a vmnet relay drop among them, is left as it was. Both audit writers (the live decision
// door and the runner spool replay) call it, so the two cannot drift.
func (d DecisionLog) DestCategoryFields(fields map[string]any, systemHosts []string) {
	if d.Decision != Deny || (d.RuleSource != RuleSourcePolicyDenied && d.RuleSource != RuleSourceDefaultDeny) {
		return
	}
	if slices.Contains(systemHosts, domainmatch.CanonHost(d.Request.Host)) {
		fields["dest_category"] = DestCategoryAppleSystemService
	}
}
