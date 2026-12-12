// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gatewayidentity

import "testing"

// A run's declared client and environment are signed as flat claims, and a run that declared none carries neither key.
func TestSignCarriesTheRunsClientAndEnvironment(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	for _, tc := range []struct {
		name, client, environment string
	}{
		{"both", "acme", "prod"},
		{"client only", "acme", ""},
		{"environment only", "", "prod"},
		{"neither", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClaims()
			c.Client, c.Environment = tc.client, tc.environment
			token, _, err := s.Sign(c, 0)
			if err != nil {
				t.Fatalf("Sign: %v", err)
			}
			m := claimsOf(t, token)
			for key, want := range map[string]string{"wardyn_client": tc.client, "wardyn_environment": tc.environment} {
				v, has := m[key]
				if want == "" && has || want != "" && v != want {
					t.Errorf("%s = %v (present %v), want %q", key, v, has, want)
				}
			}
		})
	}
}
