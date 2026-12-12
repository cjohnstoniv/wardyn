// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// ServiceSponsorshipSQL is true when person p has held a current sponsorship of si (alias si) since s, unbroken:
// p is si's sponsor and s is when it became so, or p is a co-sponsor of si's current sponsorship since s.
func ServiceSponsorshipSQL(p, s string) string {
	return `((si.sponsor = ` + p + ` AND ` + s + ` = GREATEST(si.sponsor_since, si.primary_since))
	   OR EXISTS (SELECT 1 FROM service_identity_sponsors cs WHERE cs.service_name = si.name AND cs.sponsor = ` + p + `
	              AND cs.since = ` + s + ` AND cs.granted_under = si.sponsor_since))`
}

// ServiceCoSponsorSQL is true when person p is a co-sponsor of si's current sponsorship (alias si), whenever they
// became one. Every unlocked reader that asks "does p sponsor si" writes (si.sponsor = p OR this fragment for p), but
// the member run list, which writes the two as a UNION so the planner keeps the creator index.
func ServiceCoSponsorSQL(p string) string {
	return `EXISTS (SELECT 1 FROM service_identity_sponsors cs WHERE cs.service_name = si.name AND cs.sponsor = ` + p + `
	          AND cs.granted_under = si.sponsor_since)`
}

// TokenSponsorSQL and TokenSponsorSinceSQL are the sponsorship token t (alias t) was made under.
const TokenSponsorSQL = `(CASE WHEN t.sponsor = '' THEN si.sponsor ELSE t.sponsor END)`
const TokenSponsorSinceSQL = `(CASE WHEN t.sponsor = '' THEN GREATEST(si.sponsor_since, si.primary_since) ELSE t.sponsor_since END)`
