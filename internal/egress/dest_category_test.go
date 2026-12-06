// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import "testing"

// DestCategoryFields tags a deny of a destination class (the host list's or a vmnet relay drop) of a host on the
// list given, matched exactly, whatever the run's policy covers; the same destination is tagged the same whoever
// asked. An unattributed vmnet UDP drop names no listed host and stays untagged.
func TestDestCategoryFields(t *testing.T) {
	hosts := []string{"gdmf.apple.com", "mesu.apple.com"}
	dl := func(d Decision, rule, host string, relayed bool) DecisionLog {
		return DecisionLog{Request: Request{Host: host, Port: 443, Relayed: relayed}, Decision: d, RuleSource: rule}
	}
	for name, tc := range map[string]struct {
		dl    DecisionLog
		hosts []string
		want  bool
	}{
		"deny list, task":                 {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", false), hosts, true},
		"deny list, guest":                {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", true), hosts, true},
		"not on the allow list":           {dl(Deny, RuleSourceDefaultDeny, "mesu.apple.com", false), hosts, true},
		"case and trailing dot":           {dl(Deny, RuleSourcePolicyDenied, "GDMF.Apple.com.", false), hosts, true},
		"no list (not a macOS VM)":        {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", false), nil, false},
		"subdomain of a listed host":      {dl(Deny, RuleSourcePolicyDenied, "x.gdmf.apple.com", false), hosts, false},
		"host off the list":               {dl(Deny, RuleSourcePolicyDenied, "courier.push.apple.com", false), hosts, false},
		"unattributed vmnet udp":          {dl(Deny, "vmnet:udp", "17.253.144.10", true), hosts, false},
		"vmnet drop naming the host":      {dl(Deny, "vmnet:sni-mismatch", "gdmf.apple.com", true), hosts, true},
		"attributed vmnet udp":            {dl(Deny, "vmnet:udp", "gdmf.apple.com", true), hosts, true},
		"unattributed vmnet udp, no name": {dl(Deny, "vmnet:udp", "", true), hosts, false},
		// Rev 3.1: by destination and refusal class even for a covered name. An explicit deny of a listed host the
		// operator also allows is policy:denied; a listed host on a port its allow does not cover is default-deny.
		"allow plus explicit deny": {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", false), hosts, true},
		"port the allow misses":    {DecisionLog{Request: Request{Host: "gdmf.apple.com", Port: 8443}, Decision: Deny, RuleSource: RuleSourceDefaultDeny}, hosts, true},
		"approval denied":          {dl(Deny, "approval:denied", "gdmf.apple.com", false), hosts, false},
		"method rule":              {dl(Deny, "policy:method", "gdmf.apple.com", false), hosts, false},
		"network fault":            {dl(Deny, RuleSourceDialFailed, "gdmf.apple.com", false), hosts, false},
		"allow":                    {dl(Allow, RuleSourcePolicyAllowed, "gdmf.apple.com", false), hosts, false},
		"hold":                     {dl(Pending, "approval:pending", "gdmf.apple.com", false), hosts, false},
		"call end":                 {dl(CallEnded, RuleSourcePolicyDenied, "gdmf.apple.com", false), hosts, false},
	} {
		fields := map[string]any{}
		tc.dl.DestCategoryFields(fields, tc.hosts)
		got, has := fields["dest_category"]
		if has != tc.want || (has && got != DestCategoryAppleSystemService) || len(fields) > 1 {
			t.Errorf("%s: fields %v, want tagged %v", name, fields, tc.want)
		}
	}
}
