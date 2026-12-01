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

// invalid_scope answers scope_refused whatever its description says: one naming openid, one listing openid among
// the supported scopes, one naming another scope and one echoing the whole request all read the same, since a
// description is never parsed. consent and interaction keep their own codes; every other code, one mentioning
// OpenID included, keeps exchange_failed.
func TestEndpointOIDCOpenID_AuthorityErrorReason(t *testing.T) {
	for _, tc := range []struct {
		name, code, desc, want string
	}{
		{"invalid_scope naming openid", "invalid_scope", "The requested scope 'openid' is not allowed for this client", reasonEndpointOIDCScopeRefused},
		{"invalid_scope listing openid as supported", "invalid_scope", "Scope api.write is not allowed; supported scopes include openid", reasonEndpointOIDCScopeRefused},
		{"invalid_scope echoing the whole request", "invalid_scope", "Requested scopes 'openid offline_access api.write' include one that is not allowed: api.write", reasonEndpointOIDCScopeRefused},
		{"a bare invalid_scope", "invalid_scope", "", reasonEndpointOIDCScopeRefused},
		{"invalid_scope carrying the consent code keeps consent", "invalid_scope", "AADSTS65001 consent is needed", string(ADOEntraFailureConsentRequired)},
		{"invalid_client mentioning openid", "invalid_client", "client not registered for openid", adoCaptureExchangeFailed},
		{"invalid_grant mentioning openid", "invalid_grant", "code issued for scope openid has expired", adoCaptureExchangeFailed},
		{"consent keeps its code", entraOAuthConsentRequired, "openid", string(ADOEntraFailureConsentRequired)},
		{"interaction keeps its code", entraOAuthInteractionRequired, "openid", string(ADOEntraFailureInteractionRequired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := endpointOIDCAuthorityErrorReason(tc.code, tc.desc); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

// An OAuth code an authority sends is logged only when it is code-shaped.
func TestOAuthCodeForLog(t *testing.T) {
	if got := oauthCodeForLog("invalid_scope"); got != "invalid_scope" {
		t.Errorf("a code = %q", got)
	}
	for _, code := range []string{"Bearer abc.def", "invalid scope; token=xyz", strings.Repeat("a", 65), ""} {
		if got := oauthCodeForLog(code); got != "an unrecognised error code" {
			t.Errorf("%q logged as %q", code, got)
		}
	}
}

// End to end, at both places an authority can refuse (the redirect back and the token endpoint), and a successful
// token response with no identity token under either binding. Nothing is stored, the one audit row is a failure,
// and the redirect carries the fixed code and nothing the authority wrote.
func TestEndpointOIDCOpenID_RefusalsEndToEnd(t *testing.T) {
	const marker = "secret-ish-value"
	redirect := func(code, desc string) func(t *testing.T, f *oidcFlow) *http.Response {
		return func(t *testing.T, f *oidcFlow) *http.Response {
			at := f.begin(t, oidcPersonSub)
			q := url.Values{"state": at.q["state"], "error": {code}, "error_description": {desc}}
			return f.callback(oidcPersonSub, q, at.cookies).Result()
		}
	}
	tokenEndpoint := func(code, desc string) func(t *testing.T, f *oidcFlow) *http.Response {
		return func(t *testing.T, f *oidcFlow) *http.Response {
			edit := func(m map[string]any) {
				for k := range m {
					delete(m, k)
				}
				m["error"], m["error_description"] = code, desc
			}
			f.tokenEdit.Store(&edit)
			_, w := f.capture(t, oidcPersonSub)
			return w.Result()
		}
	}
	supported := "AADSTS70011 scope api.write is not allowed; supported scopes include openid; " + marker
	echoed := "AADSTS70011 requested scopes 'openid offline_access api.write' are not all allowed; " + marker
	client := "OpenID client unknown: " + marker
	for _, tc := range []struct {
		name, binding, want string
		run                 func(t *testing.T, f *oidcFlow) *http.Response
	}{
		{"redirect: invalid_scope listing openid as supported", "", reasonEndpointOIDCScopeRefused, redirect("invalid_scope", supported)},
		{"redirect: invalid_scope echoing the whole request", "", reasonEndpointOIDCScopeRefused, redirect("invalid_scope", echoed)},
		{"redirect: invalid_client mentioning OpenID", "", adoCaptureExchangeFailed, redirect("invalid_client", client)},
		{"token endpoint: invalid_scope listing openid as supported", "", reasonEndpointOIDCScopeRefused, tokenEndpoint("invalid_scope", supported)},
		{"token endpoint: invalid_scope echoing the whole request", "", reasonEndpointOIDCScopeRefused, tokenEndpoint("invalid_scope", echoed)},
		{"token endpoint: invalid_client mentioning OpenID", "", adoCaptureExchangeFailed, tokenEndpoint("invalid_client", client)},
		{"a successful response with no identity token, console binding", "", reasonEndpointOIDCIDTokenMissing, func(t *testing.T, f *oidcFlow) *http.Response {
			f.fake.SetOmitIDToken(true)
			_, w := f.capture(t, oidcPersonSub)
			return w.Result()
		}},
		{"a successful response with no identity token, none binding", types.OIDCBindingNone, reasonEndpointOIDCIDTokenMissing, func(t *testing.T, f *oidcFlow) *http.Response {
			f.fake.SetOmitIDToken(true)
			_, w := f.capture(t, oidcPersonSub)
			return w.Result()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOIDCFlow(t, tc.binding)
			res := tc.run(t, f)
			loc := res.Header.Get("Location")
			if res.StatusCode != http.StatusFound || loc != f.errorRedirect(tc.want) {
				t.Fatalf("status %d Location %q; want the %s refusal", res.StatusCode, loc, tc.want)
			}
			if strings.Contains(loc, "AADSTS") || strings.Contains(loc, marker) {
				t.Errorf("the redirect echoes the authority's description: %q", loc)
			}
			if _, found := f.stored(t, oidcPersonSub); found {
				t.Fatal("stored a sign-in the authority refused")
			}
			if rows := f.audit.find(endpointOIDCCapturedAction); len(rows) != 1 || rows[0].Outcome != "failure" {
				t.Fatalf("audit rows = %+v; want one failure row", rows)
			}
			if strings.Contains(f.auditText(), marker) || strings.Contains(f.logs.String(), marker) {
				t.Error("the audit row or the log carries the authority's description")
			}
		})
	}
}

// A row with require_id_token false asks for no openid; an invalid_scope there is about another scope, and still
// answers scope_refused.
func TestEndpointOIDCOpenID_ARowThatAsksForNoOpenIDStillSaysScopeRefused(t *testing.T) {
	f := newOIDCFlow(t, types.OIDCBindingNone)
	off := noIDTokenRow(f.row)
	f.site.set(func(b *types.ModelProviders) { b.Providers[0] = off })
	f.row = off
	at := f.begin(t, oidcPersonSub)
	q := url.Values{"state": at.q["state"], "error": {"invalid_scope"}}
	if w := f.callback(oidcPersonSub, q, at.cookies); w.Header().Get("Location") != f.errorRedirect(reasonEndpointOIDCScopeRefused) {
		t.Fatalf("Location %q; want scope_refused", w.Header().Get("Location"))
	}
}
