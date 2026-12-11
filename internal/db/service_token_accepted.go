// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// ServiceTokenAcceptedSQL is the part of the service identity token rule that mirrors what authentication still
// accepts, over an api_tokens row t joined to its service_identities row si: the identity is neither suspended nor
// retired, the token was minted after sponsor_since, the token's own sponsor (TokenSponsorSQL) holds the sponsorship
// it was made under (ServiceSponsorshipSQL), that sponsor has no deactivated or purged identity row, and no
// revocation cut of that sponsor or the global one ends it (ordered by rev_seq when the token recorded one, else by
// time). It takes no parameters. It lives here so the expiry sweep (internal/store) and the notice worker
// (internal/notify), which store imports, apply one rule. It is a const written out in full, because a const cannot
// call a function; a test holds it equal to the text composed from those fragments.
const ServiceTokenAcceptedSQL = `
si.suspended_at IS NULL AND si.retired_at IS NULL AND t.created_at > si.sponsor_since
   AND t.created_at > (CASE WHEN t.sponsor = '' THEN GREATEST(si.sponsor_since, si.primary_since) ELSE t.sponsor_since END)
   AND ((si.sponsor = (CASE WHEN t.sponsor = '' THEN si.sponsor ELSE t.sponsor END) AND (CASE WHEN t.sponsor = '' THEN GREATEST(si.sponsor_since, si.primary_since) ELSE t.sponsor_since END) = GREATEST(si.sponsor_since, si.primary_since))
   OR EXISTS (SELECT 1 FROM service_identity_sponsors cs WHERE cs.service_name = si.name AND cs.sponsor = (CASE WHEN t.sponsor = '' THEN si.sponsor ELSE t.sponsor END)
              AND cs.since = (CASE WHEN t.sponsor = '' THEN GREATEST(si.sponsor_since, si.primary_since) ELSE t.sponsor_since END) AND cs.granted_under = si.sponsor_since))
   AND NOT EXISTS (SELECT 1 FROM principal_identities pi WHERE pi.principal = (CASE WHEN t.sponsor = '' THEN si.sponsor ELSE t.sponsor END)
                    AND (pi.deactivated_at IS NOT NULL OR pi.purged_at IS NOT NULL))
   AND NOT EXISTS (SELECT 1 FROM oidc_session_revocations r WHERE (r.sub = (CASE WHEN t.sponsor = '' THEN si.sponsor ELSE t.sponsor END) OR r.sub = '')
                    AND CASE WHEN t.rev_seq > 0 THEN r.seq > t.rev_seq ELSE r.revoked_at >= t.created_at END)`
