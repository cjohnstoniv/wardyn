// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// ServiceTokenAcceptedSQL is the part of the service identity token rule that mirrors what authentication still
// accepts, over an api_tokens row t joined to its service_identities row si: the identity is neither suspended nor
// retired, the token was minted after sponsor_since, the sponsor has no deactivated or purged identity row, and no
// revocation cut of the sponsor or the global one ends it (ordered by rev_seq when the token recorded one, else by
// time). It takes no parameters. It lives here so the expiry sweep (internal/store) and the notice worker
// (internal/notify), which store imports, apply one rule.
const ServiceTokenAcceptedSQL = `
si.suspended_at IS NULL AND si.retired_at IS NULL AND t.created_at > si.sponsor_since
   AND NOT EXISTS (SELECT 1 FROM principal_identities pi WHERE pi.principal = si.sponsor
                    AND (pi.deactivated_at IS NOT NULL OR pi.purged_at IS NOT NULL))
   AND NOT EXISTS (SELECT 1 FROM oidc_session_revocations r WHERE (r.sub = si.sponsor OR r.sub = '')
                    AND CASE WHEN t.rev_seq > 0 THEN r.seq > t.rev_seq ELSE r.revoked_at >= t.created_at END)`
