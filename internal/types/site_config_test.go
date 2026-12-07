// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"testing"
	"time"
)

func TestSiteSessions_UnconfirmedBudget(t *testing.T) {
	n := func(v int) *int { return &v }
	var nilBlock *SiteSessions
	for name, tc := range map[string]struct {
		s    *SiteSessions
		want time.Duration
	}{
		"a nil block": {nilBlock, 30 * time.Second},
		"a nil field": {&SiteSessions{}, 30 * time.Second},
		"0":           {&SiteSessions{UnconfirmedBudgetSec: n(0)}, 0},
		"45":          {&SiteSessions{UnconfirmedBudgetSec: n(45)}, 45 * time.Second},
		"120":         {&SiteSessions{UnconfirmedBudgetSec: n(120)}, 120 * time.Second},
	} {
		if got := tc.s.UnconfirmedBudget(); got != tc.want {
			t.Errorf("%s: UnconfirmedBudget() = %v, want %v", name, got, tc.want)
		}
	}
}

// EgressPostQuantum is require only for a stored value that is exactly require: report, a stray value or a
// differently cased one reads as the default.
func TestEgressPostQuantum_RequireOnlyOnExactMatch(t *testing.T) {
	for stored, want := range map[string]string{"require": "require", "": "", "report": "", "Require": "", "require ": "", "on": ""} {
		sc := SiteConfig{Egress: &SiteEgress{TLS: &SiteEgressTLS{PostQuantum: stored}}}
		if got := sc.EgressPostQuantum(); got != want {
			t.Errorf("stored %q: got %q, want %q", stored, got, want)
		}
	}
	if got := (SiteConfig{}).EgressPostQuantum(); got != "" {
		t.Errorf("unset: got %q", got)
	}
}
