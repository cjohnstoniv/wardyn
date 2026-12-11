// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"log/slog"

	"github.com/cjohnstoniv/wardyn/internal/clientassertion"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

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
		if !rec.isKey() || g.ClientAssertionAudience == "" {
			return tokenAuthority{}, false // a key record is needed, and an audience a save by an older server may have dropped
		}
		return tokenAuthority{tokenURL: rec.TokenURL, clientID: rec.ClientID}, true
	default:
		return tokenAuthority{}, false
	}
}

// signServiceGrantAssertion signs one client assertion for a key grant's token request with the record's key. Each
// request signs its own: it is never cached or sent twice.
func (s *Server) signServiceGrantAssertion(rec serviceGrantRecord, g *types.ProviderServiceGrant) (string, error) {
	return clientassertion.Sign(rec.PrivateKey, rec.Alg, cmp.Or(g.ClientAssertionTyp, clientassertion.TypJWT),
		rec.KeyID, rec.X5TS256, rec.ClientID, g.ClientAssertionAudience, s.cfg.Now())
}

// signServiceGrantRequest sets a key record's request authority to carry its signed assertion, and leaves any other
// record's untouched. A failure is logged without key material and is not definitive: the next attempt signs again.
func (s *Server) signServiceGrantRequest(ta *tokenAuthority, rec serviceGrantRecord, g *types.ProviderServiceGrant, uid string) *serviceGrantError {
	if !rec.isKey() {
		return nil
	}
	assertion, err := s.signServiceGrantAssertion(rec, g)
	if err != nil {
		slog.Error("wardynd: a service grant's client assertion could not be signed; no token request is sent",
			slog.String("provider_uid", uid), slog.Any("err", err))
		return svcFail(svcReasonUnavailable, false)
	}
	ta.clientAssertion = assertion
	return nil
}
