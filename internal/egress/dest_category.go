// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
)

// DestCategoryAppleSystemService is the dest_category of a macOS VM run's refusal of a request to one of Apple's
// background service hosts (deploy/macos-guest/boot-hosts.json).
const DestCategoryAppleSystemService = "apple_system_service"

// DestCategoryFields adds dest_category to an egress audit row's data: DestCategoryAppleSystemService on a deny of a
// request to a host on systemHosts, matched exactly, when the deny is of a destination class: the host list's
// (RuleSourcePolicyDenied or RuleSourceDefaultDeny) or the vmnet relay's ("vmnet:<reason>", which then names the
// host). systemHosts is a macOS VM run's boot hosts and nil for every other run. The tag is by destination and
// refusal class only, even for a name the run's policy covers: neither writer holds the run's effective policy
// (the live door reads only the run row, and a spool replay can cross a policy change). So it names the
// destination, never who asked, and a filter on it also hides refusals the operator configured: an explicit deny of
// a listed host the operator also allows, and a default-deny of a listed host on a port its allow does not cover.
// A task's own request to a listed host is tagged the same. Every other row is left as it was, an unattributed
// vmnet UDP drop (an address or no name) among them. Both audit writers (the live decision door and the runner
// spool replay) call it, so the two cannot drift.
func (d DecisionLog) DestCategoryFields(fields map[string]any, systemHosts []string) {
	if d.Decision != Deny || !destinationRefusal(d.RuleSource) {
		return
	}
	if slices.Contains(systemHosts, domainmatch.CanonHost(d.Request.Host)) {
		fields["dest_category"] = DestCategoryAppleSystemService
	}
}

// destinationRefusal reports a rule source that refuses a request for its destination: the host list's two, and
// every vmnet relay drop.
func destinationRefusal(ruleSource string) bool {
	return ruleSource == RuleSourcePolicyDenied || ruleSource == RuleSourceDefaultDeny || strings.HasPrefix(ruleSource, "vmnet:")
}
