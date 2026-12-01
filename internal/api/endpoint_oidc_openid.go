// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"regexp"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// endpointOIDCNoIDTokenRefusal is bindEndpointOIDCIdentity's sentence for a token response with no identity token
// on a row that asked for one. redeemEntraCode answers it as reasonEndpointOIDCIDTokenMissing, not identity_binding:
// nobody else's account was offered, the authority just never issued the token.
const endpointOIDCNoIDTokenRefusal = "The authority returned no identity token, so this sign-in could not be bound to your session"

// oauthInvalidScope is the OAuth error an authority answers when it will not grant a scope it was asked for.
const oauthInvalidScope = "invalid_scope"

// openIDScopeWord is the scope openid named on its own in a description: lowercase, as OAuth scopes are
// case-sensitive, and not part of a longer word, host or URL ("OpenID Connect", "openid.net" and
// "openid-configuration" are not it).
var openIDScopeWord = regexp.MustCompile(`(^|[^A-Za-z0-9_./:-])openid($|[^A-Za-z0-9_./:-])`)

// endpointOIDCOpenIDRefused reports whether an authority's OAuth error, on the redirect back or at the token
// endpoint, is a refusal of the openid scope for a row that asks for it: invalid_scope, and a description that
// names openid. A bare invalid_scope can be about offline_access or the row's own scopes, and no other error
// code is a scope refusal, so both stay exchange_failed. A row with require_id_token false asks for no openid.
// The description is read here to classify only: it never reaches the redirect or the audit row, and a log line
// gets at most the AADSTS number in it (aadstsSuffix).
func endpointOIDCOpenIDRefused(o *types.ProviderOIDC, code, desc string) bool {
	return o != nil && o.IDTokenRequired() && code == oauthInvalidScope && openIDScopeWord.MatchString(desc)
}

// endpointOIDCAuthorityErrorReason is the callback code for an authority's OAuth error on a custom endpoint row:
// id_token_missing when exchange_failed would otherwise hide that openid was refused, else what every capture
// answers. consent_required and interaction_required keep their own codes, since their remedy is different.
func endpointOIDCAuthorityErrorReason(o *types.ProviderOIDC, code, desc string) string {
	reason := adoCaptureErrorCode(classifyADOEntraError(code, desc))
	if reason == adoCaptureExchangeFailed && endpointOIDCOpenIDRefused(o, code, desc) {
		return reasonEndpointOIDCIDTokenMissing
	}
	return reason
}
