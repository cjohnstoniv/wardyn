// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
)

// DestCategoryAppleSystemService is the dest_category of a macOS VM run's refusal of a request to one of Apple's
// background service hosts (deploy/macos-guest/boot-hosts.json and system-service-hosts.json).
const DestCategoryAppleSystemService = "apple_system_service"

// DestCategoryFields adds dest_category to an egress audit row's data: DestCategoryAppleSystemService on a deny of a
// request to a host on systemHosts, matched exactly or under a `*.` entry, when the deny is of a destination class: the host list's
// (RuleSourcePolicyDenied or RuleSourceDefaultDeny) or a vmnet relay drop that refuses the named host itself
// (destinationRefusal). systemHosts is a macOS VM run's boot and tag-only hosts and nil for every other run. The tag is by destination and
// refusal class only, even for a name the run's policy covers: neither writer holds the run's effective policy
// (the live door reads only the run row, and a spool replay can cross a policy change). So it names the
// destination, never who asked, and a filter on it also hides refusals the operator configured: an explicit deny of
// a listed host the operator also allows, and a default-deny of a listed host on a port its allow does not cover.
// A task's own request to a listed host is tagged the same. Every other row is left as it was: a vmnet drop that
// names only an address (udp, literal-ip) or nothing (dropped-frame), and a protocol or identity anomaly on a named
// flow (sni-mismatch, host-mismatch, sni-missing), which may be a spoof of a listed name and must stay in view. Both audit writers (the live decision door and the runner
// spool replay) call it, so the two cannot drift.
func (d DecisionLog) DestCategoryFields(fields map[string]any, systemHosts []string) {
	if d.Decision != Deny || !destinationRefusal(d.RuleSource) {
		return
	}
	if systemHost(domainmatch.CanonHost(d.Request.Host), systemHosts) {
		fields["dest_category"] = DestCategoryAppleSystemService
	}
}

// systemHost reports whether a canonical host is on list: equal to an entry, or under a `*.` entry (label boundary,
// never the entry's own suffix name).
func systemHost(host string, list []string) bool {
	if slices.Contains(list, host) {
		return true
	}
	for _, entry := range list {
		if _, wild, _ := domainmatch.Classify(entry); wild != "" && domainmatch.MatchWild(host, []string{wild}) {
			return true
		}
	}
	return false
}

// destinationRefusal reports a rule source that refuses a request for its destination: the host list's two, and the
// vmnet relay drops that refuse a flow to a name for what it is, not for how it presented itself (not-http,
// first-flight-timeout, tunnel-limit). The list is closed: a vmnet reason added later is untagged until named here.
func destinationRefusal(ruleSource string) bool {
	switch ruleSource {
	case RuleSourcePolicyDenied, RuleSourceDefaultDeny, "vmnet:not-http", "vmnet:first-flight-timeout", "vmnet:tunnel-limit":
		return true
	}
	return false
}
