// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// overage_denial_hook_test.go pins that every terminal claims_overage refusal
// (role, unreadable role claim, user type) reaches the denial hook exactly
// once, and that an admitted sign-in reaches it not at all.
package oidc_test

import (
	"net/http"
	"testing"
	"time"

	writoidc "github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

func TestClaimsOverageRefusalReportedOnce(t *testing.T) {
	roleMap := map[string]string{"walled-contractors": writoidc.RoleUser}
	cases := []struct {
		name  string
		sign  func(t *testing.T) (*idpEnv, *writoidc.Authenticator)
		wants []string
	}{
		{"role overage", func(t *testing.T) (*idpEnv, *writoidc.Authenticator) {
			env := newIdPEnv(t)
			auth := env.newRoleAuth(t, roleMap, writoidc.RoleAdmin, nil)
			f2BuildOverageIDToken(t, env, "sub-contractor", "contractor@corp.example")
			return env, auth
		}, []string{"claims_overage"}},
		{"unreadable role claim", func(t *testing.T) (*idpEnv, *writoidc.Authenticator) {
			env := newIdPEnv(t)
			auth := env.newRoleAuth(t, roleMap, writoidc.RoleAdmin, nil)
			env.buildIDTokenRawClaim(t, "sub-contractor", "contractor@corp.example", "groups", "walled-contractors")
			return env, auth
		}, []string{"claims_overage"}},
		{"user type overage", func(t *testing.T) (*idpEnv, *writoidc.Authenticator) {
			env := newIdPEnv(t)
			auth := env.newRoleMappingAuth(t, map[string]string{"contractors-gid": "contractor"}, writoidc.RoleUser, nil, nil,
				func(c *writoidc.Config) { c.UserTypes = &fakeUserTypeSource{list: overageTypes} })
			buildClaimOverageIDToken(t, env, "sub-pat", "pat@corp.example", "groups", "", nil)
			return env, auth
		}, []string{"claims_overage"}},
		{"admitted sign-in", func(t *testing.T) (*idpEnv, *writoidc.Authenticator) {
			env := newIdPEnv(t)
			auth := env.newRoleAuth(t, roleMap, writoidc.RoleAdmin, nil)
			env.buildIDTokenWithRoles(t, "sub-contractor", "contractor@corp.example", nil, []string{"walled-contractors"},
				roleCallbackNonce, time.Now().Add(time.Hour))
			return env, auth
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, auth := tc.sign(t)
			var got []string
			w, _ := doCallbackVia(t, auth, auth.CallbackHandlerWithDenials(nil, func(_ *http.Request, reason string) {
				got = append(got, reason)
			}))
			if len(got) != len(tc.wants) || (len(got) == 1 && got[0] != tc.wants[0]) {
				t.Fatalf("denial hook saw %q, want %q (callback %d %q)", got, tc.wants, w.Code, w.Result().Header.Get("Location"))
			}
		})
	}
}
