// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A row that asks for an identity token and gets none, or whose authority refuses the openid scope, answers
// id_token_missing, so the console can tell the admin to turn require_id_token off. Every other authority error
// keeps the code it had.
func TestEndpointOIDCOpenID_AuthorityErrorReason(t *testing.T) {
	on := oidcRow().OIDC
	off := noIDTokenRow(oidcRow()).OIDC
	for _, tc := range []struct {
		name       string
		o          *types.ProviderOIDC
		code, desc string
		want       string
	}{
		{"invalid_scope on a row that asks for openid", on, "invalid_scope", "", reasonEndpointOIDCIDTokenMissing},
		{"a description that names openid", on, "invalid_request", "The scope 'OpenID' is not allowed for this client", reasonEndpointOIDCIDTokenMissing},
		{"invalid_scope on a row that asks for no openid", off, "invalid_scope", "", adoCaptureExchangeFailed},
		{"another refusal", on, "access_denied", "the user declined", adoCaptureExchangeFailed},
		{"consent keeps its code", on, entraOAuthConsentRequired, "openid", string(ADOEntraFailureConsentRequired)},
		{"interaction keeps its code", on, entraOAuthInteractionRequired, "openid", string(ADOEntraFailureInteractionRequired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := endpointOIDCAuthorityErrorReason(tc.o, tc.code, tc.desc); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
	if endpointOIDCOpenIDRefused(nil, oauthInvalidScope, "") || endpointOIDCOpenIDRefused(on, "", "openid") {
		t.Error("no block, or no error code, read as an openid refusal")
	}
}

// End to end: the redirect back with invalid_scope, the token endpoint's invalid_scope, and a token response with no
// identity token under either binding. Nothing is stored, the one audit row is a failure, and the redirect carries
// the fixed code and nothing the authority wrote.
func TestEndpointOIDCOpenID_RefusalsEndToEnd(t *testing.T) {
	const desc = "AADSTS70011 scope openid is not valid for client-secret-ish-value"
	for _, tc := range []struct {
		name    string
		binding string
		run     func(t *testing.T, f *oidcFlow) *http.Response
	}{
		{"the redirect back says invalid_scope", "", func(t *testing.T, f *oidcFlow) *http.Response {
			at := f.begin(t, oidcPersonSub)
			q := url.Values{"state": at.q["state"], "error": {"invalid_scope"}, "error_description": {desc}}
			return f.callback(oidcPersonSub, q, at.cookies).Result()
		}},
		{"the token endpoint says invalid_scope", "", func(t *testing.T, f *oidcFlow) *http.Response {
			edit := func(m map[string]any) {
				for k := range m {
					delete(m, k)
				}
				m["error"], m["error_description"] = "invalid_scope", desc
			}
			f.tokenEdit.Store(&edit)
			_, w := f.capture(t, oidcPersonSub)
			return w.Result()
		}},
		{"no identity token under the none binding", types.OIDCBindingNone, func(t *testing.T, f *oidcFlow) *http.Response {
			f.fake.SetOmitIDToken(true)
			_, w := f.capture(t, oidcPersonSub)
			return w.Result()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOIDCFlow(t, tc.binding)
			res := tc.run(t, f)
			loc := res.Header.Get("Location")
			if res.StatusCode != http.StatusFound || loc != f.errorRedirect(reasonEndpointOIDCIDTokenMissing) {
				t.Fatalf("status %d Location %q; want the id_token_missing refusal", res.StatusCode, loc)
			}
			if strings.Contains(loc, "AADSTS") || strings.Contains(loc, "secret") {
				t.Errorf("the redirect echoes the authority's description: %q", loc)
			}
			if _, found := f.stored(t, oidcPersonSub); found {
				t.Fatal("stored a sign-in the authority gave no identity token for")
			}
			if rows := f.audit.find(endpointOIDCCapturedAction); len(rows) != 1 || rows[0].Outcome != "failure" {
				t.Fatalf("audit rows = %+v; want one failure row", rows)
			}
			if strings.Contains(f.auditText(), "secret-ish") {
				t.Error("the audit row carries the authority's description")
			}
		})
	}
}

// A row with require_id_token false asks for no openid, so the authority's invalid_scope is about another scope and
// keeps exchange_failed.
func TestEndpointOIDCOpenID_ARowThatAsksForNoOpenIDKeepsExchangeFailed(t *testing.T) {
	f := newOIDCFlow(t, types.OIDCBindingNone)
	off := noIDTokenRow(f.row)
	f.site.set(func(b *types.ModelProviders) { b.Providers[0] = off })
	f.row = off
	at := f.begin(t, oidcPersonSub)
	q := url.Values{"state": at.q["state"], "error": {"invalid_scope"}}
	if w := f.callback(oidcPersonSub, q, at.cookies); w.Header().Get("Location") != f.errorRedirect(adoCaptureExchangeFailed) {
		t.Fatalf("Location %q; want exchange_failed", w.Header().Get("Location"))
	}
}
