// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import "testing"

// DestCategoryFields tags a deny of a destination class (the host list's, or a vmnet drop that refuses the named
// host itself) of a host on the list given, matched exactly, whatever the run's policy covers; the same destination
// is tagged the same whoever asked. A vmnet drop naming only an address, and a name or protocol anomaly on a named
// flow, stay untagged.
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
		"vmnet udp, an address":      {dl(Deny, "vmnet:udp", "17.253.144.10", true), hosts, false},
		"vmnet literal ip":           {dl(Deny, "vmnet:literal-ip", "17.253.144.10", true), hosts, false},
		"vmnet dropped frame":        {dl(Deny, "vmnet:dropped-frame", "", true), hosts, false},
		"vmnet not http":             {dl(Deny, "vmnet:not-http", "gdmf.apple.com", true), hosts, true},
		"vmnet first flight":         {dl(Deny, "vmnet:first-flight-timeout", "gdmf.apple.com", true), hosts, true},
		"vmnet tunnel limit":         {dl(Deny, "vmnet:tunnel-limit", "gdmf.apple.com", true), hosts, true},
		"vmnet sni mismatch":         {dl(Deny, "vmnet:sni-mismatch", "gdmf.apple.com", true), hosts, false},
		"vmnet host mismatch":        {dl(Deny, "vmnet:host-mismatch", "gdmf.apple.com", true), hosts, false},
		"vmnet sni missing":          {dl(Deny, "vmnet:sni-missing", "gdmf.apple.com", true), hosts, false},
		"vmnet reason not named":     {dl(Deny, "vmnet:prep-egress", "gdmf.apple.com", true), hosts, false},
		// By destination and refusal class even for a covered name: an explicit deny of a listed host the operator
		// also allows is policy:denied, and a listed host on a port its allow does not cover is default-deny.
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

// A `*.` entry on the list tags the hosts under it, never the suffix name itself or a name that only ends in it;
// an exact entry still matches only itself. A host off the list stays untagged on a policy deny and a default deny.
func TestDestCategoryFieldsWildEntry(t *testing.T) {
	hosts := []string{"gdmf.apple.com", "*.ls.apple.com", "bag.itunes.apple.com"}
	for host, want := range map[string]bool{
		"gspe35-ssl.ls.apple.com": true,
		"ls.apple.com":            false,
		"xls.apple.com":           false,
		"bag.itunes.apple.com":    true,
		"developer.apple.com":     false,
	} {
		for _, rule := range []string{RuleSourcePolicyDenied, RuleSourceDefaultDeny} {
			fields := map[string]any{}
			DecisionLog{Request: Request{Host: host, Port: 443}, Decision: Deny, RuleSource: rule}.DestCategoryFields(fields, hosts)
			if _, has := fields["dest_category"]; has != want {
				t.Errorf("%s on %s: fields %v, want tagged %v", host, rule, fields, want)
			}
		}
	}
}
