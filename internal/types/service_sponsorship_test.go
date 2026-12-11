// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"testing"
	"time"
)

func sponsoredIdentity(now time.Time) ServiceIdentity {
	return ServiceIdentity{
		Name:         "ci",
		Sponsor:      "alice",
		SponsorSince: now.Add(-48 * time.Hour),
		CoSponsors: []ServiceSponsorship{
			{Sponsor: "bob", Since: now.Add(-24 * time.Hour)},
			{Sponsor: "carol", Since: now.Add(-12 * time.Hour)},
		},
	}
}

func TestServiceSponsorshipOfSponsor(t *testing.T) {
	now := time.Now().UTC()
	si := sponsoredIdentity(now)

	got, ok := si.SponsorshipOf("alice")
	if !ok || !got.Equal(si.SponsorSince) {
		t.Fatalf("nil PrimarySince: got %v, %v; want %v, true", got, ok, si.SponsorSince)
	}

	earlier := si.SponsorSince.Add(-time.Hour)
	si.PrimarySince = &earlier
	if got, ok := si.SponsorshipOf("alice"); !ok || !got.Equal(si.SponsorSince) {
		t.Fatalf("earlier PrimarySince: got %v, %v; want %v, true", got, ok, si.SponsorSince)
	}

	later := si.SponsorSince.Add(time.Hour)
	si.PrimarySince = &later
	if got, ok := si.SponsorshipOf("alice"); !ok || !got.Equal(later) {
		t.Fatalf("later PrimarySince: got %v, %v; want %v, true", got, ok, later)
	}
}

func TestServiceSponsorshipOfOthers(t *testing.T) {
	now := time.Now().UTC()
	si := sponsoredIdentity(now)

	if got, ok := si.SponsorshipOf("bob"); !ok || !got.Equal(now.Add(-24*time.Hour)) {
		t.Fatalf("co-sponsor: got %v, %v", got, ok)
	}
	for _, p := range []string{"mallory", "", "service:ci"} {
		if got, ok := si.SponsorshipOf(p); ok || !got.IsZero() {
			t.Fatalf("SponsorshipOf(%q) = %v, %v; want zero, false", p, got, ok)
		}
	}
	// An identity with no sponsor never gives "" a sponsorship.
	if _, ok := (ServiceIdentity{}).SponsorshipOf(""); ok {
		t.Fatal("empty identity granted the empty person a sponsorship")
	}
}

func TestServiceSponsorshipSponsorsOrder(t *testing.T) {
	si := sponsoredIdentity(time.Now().UTC())
	got := si.Sponsors()
	want := []string{"alice", "bob", "carol"}
	if len(got) != len(want) {
		t.Fatalf("Sponsors() = %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Sponsors() = %v; want %v", got, want)
		}
	}
}

func TestServiceSponsorshipTokenSponsorship(t *testing.T) {
	now := time.Now().UTC()
	si := sponsoredIdentity(now)
	later := si.SponsorSince.Add(time.Hour)
	si.PrimarySince = &later

	p, since := si.TokenSponsorship(APIToken{})
	if p != "alice" || !since.Equal(later) {
		t.Fatalf("legacy token: got %q, %v; want alice, %v", p, since, later)
	}

	bobSince := now.Add(-24 * time.Hour)
	p, since = si.TokenSponsorship(APIToken{Sponsor: "bob", SponsorSince: &bobSince})
	if p != "bob" || !since.Equal(bobSince) {
		t.Fatalf("recorded token: got %q, %v; want bob, %v", p, since, bobSince)
	}

	p, since = si.TokenSponsorship(APIToken{Sponsor: "bob"})
	if p != "bob" || !since.IsZero() {
		t.Fatalf("recorded token without a since: got %q, %v; want bob, zero", p, since)
	}
}

func TestServiceSponsorshipHoldsSponsorship(t *testing.T) {
	now := time.Now().UTC()
	si := sponsoredIdentity(now)
	bobSince := now.Add(-24 * time.Hour)

	if !si.HoldsSponsorship("bob", bobSince) {
		t.Fatal("bob with his own since does not hold")
	}
	if si.HoldsSponsorship("bob", time.Time{}) {
		t.Fatal("a zero since held")
	}
	if si.HoldsSponsorship("bob", bobSince.Add(time.Second)) {
		t.Fatal("a mismatched since held")
	}
	if si.HoldsSponsorship("mallory", bobSince) {
		t.Fatal("a stranger held")
	}
	if !si.HoldsSponsorship("alice", si.SponsorSince) {
		t.Fatal("the sponsor with sponsor_since does not hold")
	}
}

func TestServiceSponsorshipTrustSponsor(t *testing.T) {
	si := sponsoredIdentity(time.Now().UTC())
	if got := si.TrustSponsor("bob"); got != "bob" {
		t.Fatalf("a co-sponsor's trust: got %q; want bob", got)
	}
	if got := si.TrustSponsor("alice"); got != "alice" {
		t.Fatalf("the sponsor's trust: got %q; want alice", got)
	}
	for _, p := range []string{"mallory", ""} {
		if got := si.TrustSponsor(p); got != "alice" {
			t.Fatalf("TrustSponsor(%q) = %q; want the sponsor, alice", p, got)
		}
	}
}
