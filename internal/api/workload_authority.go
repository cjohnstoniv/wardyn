// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// serviceAuthority is the authority a launch acting as service identity si under sponsor binds: the
// identity a token of si carries (serviceTokenAuth), at member reach with no groups and si's user type. It is
// the identity's own authority, not one token's, so its standing is judged in identity mode (queueOwnerLive).
func serviceAuthority(si types.ServiceIdentity, sponsor string) queueAuthority {
	return queueAuthority{Sub: types.ServicePrincipalPrefix + si.Name, Role: oidc.RoleUser, UserType: si.UserType, Groups: []string{},
		Service: si.Name, Sponsor: sponsor, identityMode: true}
}

// serviceLaunchRequest is the request a launch acting as si under sponsor is made on: si's authority bound
// (bindAuthority) on a fresh context that carries nothing of whoever asked, so the create path resolves the
// ceiling, the capability rows and the pool for the service alone. The context also carries si's sponsor_since as admitted (withServiceAdmitted), so the run insert locks si's row FOR SHARE and a suspension that lands after the launch's liveness check either ends the run or refuses it. cancel releases it.
// The launch speaks for sponsor while they hold a current sponsorship of si, else for si's sponsor (a binding's
// sponsor who was removed), and the run insert re-checks that sponsorship. It never refuses on this: a teardown
// must still end a deleted resource's run.
func serviceLaunchRequest(si types.ServiceIdentity, sponsor string) (*http.Request, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queueStartPrepTimeout)
	since, ok := si.SponsorshipOf(sponsor)
	if !ok {
		sponsor = si.Sponsor
		since, _ = si.SponsorshipOf(sponsor)
	}
	ctx = withServiceAdmitted(bindAuthority(ctx, serviceAuthority(si, sponsor), contextChoice{}), types.ServiceIdentity{Name: si.Name, SponsorSince: si.SponsorSince}, sponsor, since)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/runs", http.NoBody)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return r, cancel, nil
}
