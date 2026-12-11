// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "github.com/cjohnstoniv/wardyn/internal/types"

// serviceGrantAuthority is the token authority a mint authenticates with, from the record it read and the grant's
// client_auth. It is not ok when the record's kind and the method disagree, and for a method it does not know:
// the mint then sends nothing.
func serviceGrantAuthority(rec serviceGrantRecord, g *types.ProviderServiceGrant) (tokenAuthority, bool) {
	switch g.ClientAuth {
	case "", types.ServiceGrantClientAuthBasic, types.ServiceGrantClientAuthPost:
		if rec.isKey() {
			return tokenAuthority{}, false
		}
		return tokenAuthority{tokenURL: rec.TokenURL, clientID: rec.ClientID, clientSecret: rec.ClientSecret,
			basicAuth: g.ClientAuth != types.ServiceGrantClientAuthPost}, true
	case types.ServiceGrantClientAuthPrivateKeyJWT:
		// Signing turns this on: until it exists a key grant sends nothing.
		return tokenAuthority{}, false
	default:
		return tokenAuthority{}, false
	}
}
