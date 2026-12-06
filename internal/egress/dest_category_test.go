// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import "testing"

// DestCategoryFields tags only a deny the host list decided, of a host on the list given, matched exactly; the
// same destination is tagged the same whoever asked.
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
		"deny list, task":            {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", false), hosts, true},
		"deny list, guest":           {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", true), hosts, true},
		"not on the allow list":      {dl(Deny, RuleSourceDefaultDeny, "mesu.apple.com", false), hosts, true},
		"case and trailing dot":      {dl(Deny, RuleSourcePolicyDenied, "GDMF.Apple.com.", false), hosts, true},
		"no list (not a macOS VM)":   {dl(Deny, RuleSourcePolicyDenied, "gdmf.apple.com", false), nil, false},
		"subdomain of a listed host": {dl(Deny, RuleSourcePolicyDenied, "x.gdmf.apple.com", false), hosts, false},
		"host off the list":          {dl(Deny, RuleSourcePolicyDenied, "courier.push.apple.com", false), hosts, false},
		"unattributed vmnet udp":     {dl(Deny, "vmnet:udp", "17.253.144.10", true), hosts, false},
		"vmnet drop naming the host": {dl(Deny, "vmnet:sni-mismatch", "gdmf.apple.com", true), hosts, false},
		"approval denied":            {dl(Deny, "approval:denied", "gdmf.apple.com", false), hosts, false},
		"method rule":                {dl(Deny, "policy:method", "gdmf.apple.com", false), hosts, false},
		"network fault":              {dl(Deny, RuleSourceDialFailed, "gdmf.apple.com", false), hosts, false},
		"allow":                      {dl(Allow, RuleSourcePolicyAllowed, "gdmf.apple.com", false), hosts, false},
		"hold":                       {dl(Pending, "approval:pending", "gdmf.apple.com", false), hosts, false},
		"call end":                   {dl(CallEnded, RuleSourcePolicyDenied, "gdmf.apple.com", false), hosts, false},
	} {
		fields := map[string]any{}
		tc.dl.DestCategoryFields(fields, tc.hosts)
		got, has := fields["dest_category"]
		if has != tc.want || (has && got != DestCategoryAppleSystemService) || len(fields) > 1 {
			t.Errorf("%s: fields %v, want tagged %v", name, fields, tc.want)
		}
	}
}
