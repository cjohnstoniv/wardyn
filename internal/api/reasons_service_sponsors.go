// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of a service identity's co-sponsor routes, kept beside service_identity_sponsors.go so reasons.go stays
// under scripts/check-file-size.sh's 1000-line gate. reasonsGoFiles lists this file.

// POST /service-identities/{name}/sponsors and DELETE /service-identities/{name}/sponsors/{principal}.
const (
	reasonServiceIdentitySponsorExists           = "service_identity_sponsor_exists"            // the person already sponsors the service identity
	reasonServiceIdentitySponsorLimit            = "service_identity_sponsor_limit"             // the service identity already has the most co-sponsors
	reasonServiceIdentitySponsorNotFound         = "service_identity_sponsor_not_found"         // the person does not sponsor the service identity
	reasonServiceIdentitySponsorLast             = "service_identity_sponsor_last"              // the sponsor is removed and no co-sponsor is bound and active to take over
	reasonServiceIdentitySponsorCapUnresolved    = "service_identity_sponsor_cap_unresolved"    // a person added to a capped identity, or a co-sponsor of an identity turning its cap on, whose access cannot be read
	reasonServiceIdentitySponsorsChanged         = "service_identity_sponsors_changed"          // a write found the identity's co-sponsors or sponsor cap changed since its checks read them (409)
	reasonServiceIdentitySponsorsPeerTooOld      = "service_identity_sponsors_peer_too_old"     // a connected server is older than the co-sponsor floor
	reasonServiceIdentitySponsorsPeersUnreadable = "service_identity_sponsors_peers_unreadable" // the connected servers' releases cannot be read
)
