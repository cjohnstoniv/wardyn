// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestUnverifiedEmailAllowIsNotShownGranting: a capability allow that matches a person only through an email
// that sign-in does not vouch for grants nothing at decision time, so the explain view and the access step's
// "you or an admin" label must not count it either. With the operator's opt-in to email keys they do.
func TestUnverifiedEmailAllowIsNotShownGranting(t *testing.T) {
	t.Run("explain view", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			emailTrusted bool
			want         capExplainState
		}{
			{"unverified email", false, capExplainEveryone},
			{"email keys allowed", true, capExplainThisType},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := &permStore{capStore: &capStore{}}
				st.grants = []types.CapabilityGrant{
					grant(types.CapabilitySubjectUser, "alice@corp.example", capWorkspace, "ws-allowed", types.CapabilityAllow),
				}
				cfg := baseTestConfig(newHarness(t), st)
				cfg.OIDC = &oidc.Authenticator{}
				cfg.AllowEmailMappings = tc.emailTrusted
				srv := New(cfg)
				w := doSSO(t, srv, http.MethodGet,
					"/api/v1/permissions/explain?subject_type=user&subject=alice@corp.example&kinds="+capWorkspace, permAdmin(t), "")
				if w.Code != http.StatusOK {
					t.Fatalf("GET /permissions/explain = %d: %s", w.Code, w.Body.String())
				}
				var body explainResponse
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode: %v: %s", err, w.Body.String())
				}
				if got := explainState(body.Rows, capWorkspace, "ws-allowed"); got != tc.want {
					t.Errorf("state of the email-keyed allow = %q, want %q (rows %+v)", got, tc.want, body.Rows)
				}
			})
		}
	})

	t.Run("access decider", func(t *testing.T) {
		// capEmail is not capSub: the caller's email differs from their sub, so a row keyed on it matches only
		// through the email.
		emailAllow := grant(types.CapabilitySubjectUser, capEmail, capEgressHost, "pypi.org", types.CapabilityAllow)
		for _, tc := range []struct {
			name         string
			emailTrusted bool
			want         string
		}{
			{"unverified email", false, deciderAdmin},
			{"email keys allowed", true, deciderYouOrAdmin},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := capServer(&capStore{grants: []types.CapabilityGrant{emailAllow}, enf: map[string]bool{capEgressHost: true}})
				srv.cfg.AllowEmailMappings = tc.emailTrusted
				if got, err := srv.accessDecider(memberCtx(nil)); err != nil || got != tc.want {
					t.Errorf("decider = %q, %v; want %q", got, err, tc.want)
				}
			})
		}
	})
}
