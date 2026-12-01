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

// Only a refusal that names openid answers id_token_missing: invalid_scope with openid in its description. A bare
// invalid_scope, one about offline_access, and any other code that merely mentions OpenID keep exchange_failed;
// consent and interaction keep their own codes.
func TestEndpointOIDCOpenID_AuthorityErrorReason(t *testing.T) {
	on := oidcRow().OIDC
	off := noIDTokenRow(oidcRow()).OIDC
	for _, tc := range []struct {
		name       string
		o          *types.ProviderOIDC
		code, desc string
		want       string
	}{
		{"invalid_scope naming openid", on, "invalid_scope", "The requested scope 'openid' is not allowed for this client", reasonEndpointOIDCIDTokenMissing},
		{"invalid_scope listing openid", on, "invalid_scope", "scopes openid offline_access are not granted", reasonEndpointOIDCIDTokenMissing},
		{"a bare invalid_scope", on, "invalid_scope", "", adoCaptureExchangeFailed},
		{"invalid_scope naming offline_access", on, "invalid_scope", "The requested scope 'offline_access' is not allowed", adoCaptureExchangeFailed},
		{"invalid_scope naming an OpenID service", on, "invalid_scope", "OpenID Connect provider refused api.read; see https://openid.net/specs", adoCaptureExchangeFailed},
		{"invalid_client mentioning openid", on, "invalid_client", "client not registered for openid", adoCaptureExchangeFailed},
		{"invalid_grant mentioning openid", on, "invalid_grant", "code issued for scope openid has expired", adoCaptureExchangeFailed},
		{"invalid_scope naming openid on a row that asks for none", off, "invalid_scope", "scope openid is invalid", adoCaptureExchangeFailed},
		{"consent keeps its code", on, entraOAuthConsentRequired, "openid", string(ADOEntraFailureConsentRequired)},
		{"interaction keeps its code", on, entraOAuthInteractionRequired, "openid", string(ADOEntraFailureInteractionRequired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := endpointOIDCAuthorityErrorReason(tc.o, tc.code, tc.desc); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
	if endpointOIDCOpenIDRefused(nil, oauthInvalidScope, "openid") {
		t.Error("no sign-in block read as an openid refusal")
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
	openid := "AADSTS70011 the scope openid is not valid for " + marker
	offline := "AADSTS70011 the scope offline_access is not valid for " + marker
	client := "OpenID client unknown: " + marker
	for _, tc := range []struct {
		name, binding, want string
		run                 func(t *testing.T, f *oidcFlow) *http.Response
	}{
		{"redirect: invalid_scope naming openid", "", reasonEndpointOIDCIDTokenMissing, redirect("invalid_scope", openid)},
		{"redirect: invalid_scope naming offline_access", "", adoCaptureExchangeFailed, redirect("invalid_scope", offline)},
		{"redirect: invalid_client mentioning OpenID", "", adoCaptureExchangeFailed, redirect("invalid_client", client)},
		{"token endpoint: invalid_scope naming openid", "", reasonEndpointOIDCIDTokenMissing, tokenEndpoint("invalid_scope", openid)},
		{"token endpoint: invalid_scope naming offline_access", "", adoCaptureExchangeFailed, tokenEndpoint("invalid_scope", offline)},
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
