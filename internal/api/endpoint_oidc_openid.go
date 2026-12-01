// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// endpointOIDCNoIDTokenRefusal is bindEndpointOIDCIdentity's sentence for a token response with no identity token
// on a row that asked for one. redeemEntraCode answers it as reasonEndpointOIDCIDTokenMissing, not identity_binding:
// nobody else's account was offered, the authority just never issued the token.
const endpointOIDCNoIDTokenRefusal = "The authority returned no identity token, so this sign-in could not be bound to your session"

// oauthInvalidScope is the OAuth error an authority answers when it will not grant a scope it was asked for.
const oauthInvalidScope = "invalid_scope"

// endpointOIDCOpenIDRefused reports whether an authority's OAuth error, on the redirect back or at the token
// endpoint, reads as a refusal of the openid scope for a row that asks for it: invalid_scope, or any error whose
// description names openid. A row with require_id_token false asks for no openid, so it is never this. The
// description is only read here, never echoed: it can carry what the authority was sent.
func endpointOIDCOpenIDRefused(o *types.ProviderOIDC, code, desc string) bool {
	if o == nil || !o.IDTokenRequired() || code == "" {
		return false
	}
	return code == oauthInvalidScope || strings.Contains(strings.ToLower(desc), entraOpenIDScope)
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
