// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "time"

// MaxServiceCoSponsors is the most co-sponsors a service identity may have.
const MaxServiceCoSponsors = 10

// ServiceSponsorship is one co-sponsor of a service identity and when they became one.
type ServiceSponsorship struct {
	Sponsor string    `json:"sponsor"`
	Since   time.Time `json:"since"`
}

// SponsorshipOf is when p began holding a current sponsorship of the identity, and whether p holds one. The sponsor
// holds it since the later of SponsorSince and PrimarySince; a co-sponsor since their own row's Since. "" and
// anyone else hold none. It is the Go mirror of db.ServiceSponsorshipSQL; the two must agree.
func (s ServiceIdentity) SponsorshipOf(p string) (time.Time, bool) {
	if p == "" {
		return time.Time{}, false
	}
	if p == s.Sponsor {
		since := s.SponsorSince
		if s.PrimarySince != nil && s.PrimarySince.After(since) {
			since = *s.PrimarySince
		}
		return since, true
	}
	for _, c := range s.CoSponsors {
		if c.Sponsor == p {
			return c.Since, true
		}
	}
	return time.Time{}, false
}

// Sponsors lists every current sponsor: the sponsor first, then the co-sponsors in order.
func (s ServiceIdentity) Sponsors() []string {
	out := make([]string, 0, 1+len(s.CoSponsors))
	out = append(out, s.Sponsor)
	for _, c := range s.CoSponsors {
		out = append(out, c.Sponsor)
	}
	return out
}

// TokenSponsorship is the sponsor a service identity's token was made under, and since when. A token an earlier
// release made records neither, and stands for the identity's sponsor.
func (s ServiceIdentity) TokenSponsorship(t APIToken) (string, time.Time) {
	if t.Sponsor == "" {
		since, _ := s.SponsorshipOf(s.Sponsor)
		return s.Sponsor, since
	}
	var since time.Time
	if t.SponsorSince != nil {
		since = *t.SponsorSince
	}
	return t.Sponsor, since
}

// HoldsSponsorship reports whether p still holds, unbroken since the given time, a current sponsorship of the
// identity. A zero since never holds one.
func (s ServiceIdentity) HoldsSponsorship(p string, since time.Time) bool {
	have, ok := s.SponsorshipOf(p)
	return ok && !since.IsZero() && have.Equal(since)
}

// TrustSponsor is the sponsor an inbound trust speaks for: the person who confirmed it while they still sponsor the
// identity, else the identity's sponsor.
func (s ServiceIdentity) TrustSponsor(confirmedBy string) string {
	if _, ok := s.SponsorshipOf(confirmedBy); ok {
		return confirmedBy
	}
	return s.Sponsor
}
