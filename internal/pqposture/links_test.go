// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"strings"
	"testing"
)

// The posture keeps configured, observed and certificate authentication apart, and opaque and ingress links
// report unknown.
func TestLinks_SeparatesConfiguredObservedAndCertAuth(t *testing.T) {
	groups := []string{"X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024"}
	by := func(ls []Link) map[string]Link {
		m := map[string]Link{}
		for _, l := range ls {
			if l.Configured == "" || l.Observed == "" || l.CertAuth == "" {
				t.Fatalf("link %s leaves a column empty: %+v", l.Name, l)
			}
			m[l.Name] = l
		}
		return m
	}
	report := by(Links(groups, false, "", false, true))
	if report["egress-opaque-connect"].Observed != ObservedUnknown || report["public-api"].Observed != ObservedUnknown {
		t.Fatalf("opaque and ingress links must report unknown: %+v %+v", report["egress-opaque-connect"], report["public-api"])
	}
	if !strings.Contains(report["wardyn-peers"].Configured, "X25519MLKEM768") || report["egress-origin-leg"].Observed != "origin_tls_group, per connection" {
		t.Fatalf("peers/origin: %+v %+v", report["wardyn-peers"], report["egress-origin-leg"])
	}
	for _, l := range report {
		if l.Name != "egress-opaque-connect" && l.Name != "public-api" && !strings.Contains(l.CertAuth, "classical") && !strings.Contains(l.CertAuth, "operator") {
			t.Errorf("%s cert auth = %q, want it named classical", l.Name, l.CertAuth)
		}
	}
	require := by(Links(groups[1:], true, SSHRequire, false, false))
	if !strings.Contains(require["egress-opaque-connect"].Configured, "refused") || require["ssh-gateway"].Configured != "mlkem768x25519-sha256" {
		t.Fatalf("require: %+v %+v", require["egress-opaque-connect"], require["ssh-gateway"])
	}
	if strings.Contains(require["wardyn-peers"].Configured, "X25519MLKEM768") {
		t.Fatal("a FIPS group list was not used")
	}
}
