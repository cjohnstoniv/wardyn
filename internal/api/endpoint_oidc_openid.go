// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// endpointOIDCNoIDTokenRefusal is bindEndpointOIDCIdentity's sentence for a token response with no identity token
// on a row that asked for one. redeemEntraCode answers it as reasonEndpointOIDCIDTokenMissing, not identity_binding:
// nobody else's account was offered, the authority just never issued the token.
const endpointOIDCNoIDTokenRefusal = "The authority returned no identity token, so this sign-in could not be bound to your session"

// oauthInvalidScope is the OAuth error an authority answers when it will not grant a scope it was asked for.
const oauthInvalidScope = "invalid_scope"

// endpointOIDCScopeReason narrows a custom endpoint sign-in's exchange_failed to scope_refused when the authority's
// OAuth error, on the redirect back or at the token endpoint, is invalid_scope. Which scope was refused is not
// guessed: an error description is free text that can list the scopes an authority does support as easily as
// the one it refused, so it is never read here. Every other reason, consent_required and interaction_required
// among them, is returned as it came.
func endpointOIDCScopeReason(reason, code string) string {
	if reason == adoCaptureExchangeFailed && code == oauthInvalidScope {
		return reasonEndpointOIDCScopeRefused
	}
	return reason
}

// endpointOIDCAuthorityErrorReason is the callback code for an authority's OAuth error on a custom endpoint row:
// what every capture answers, with invalid_scope as scope_refused.
func endpointOIDCAuthorityErrorReason(code, desc string) string {
	return endpointOIDCScopeReason(adoCaptureErrorCode(classifyADOEntraError(code, desc)), code)
}
