// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A service grant that authenticates with a signed client assertion: its write-time rules, its digest, the
// record kinds, and the mint's refusal to send anything when the record's kind and the method disagree.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	svcAssertionAudience = "https://idp.example.test/issuer"
	svcFakePrivateKey    = "-----BEGIN PRIVATE KEY-----\nsvc-private-key-body-0001-abcdefgh\n-----END PRIVATE KEY-----\n"
)

// svcWithGrant is the fixture's row with its grant edited.
func svcWithGrant(f *svcFix, edit func(*types.ProviderServiceGrant)) types.ModelProvider {
	p := f.provider()
	g := *p.OIDC.ServiceGrant
	edit(&g)
	o := *p.OIDC
	o.ServiceGrant = &g
	p.OIDC = &o
	return p
}

func TestServiceGrant_DigestOfSecretMethodsIsUnchanged(t *testing.T) {
	f := newSvcFix(t)
	for _, auth := range []string{"", types.ServiceGrantClientAuthBasic, types.ServiceGrantClientAuthPost} {
		p := svcWithGrant(f, func(g *types.ProviderServiceGrant) {
			g.ClientAuth = auth
			g.Audience = "api://aud"
		})
		g := p.OIDC.ServiceGrant
		lanes := map[string][3]string{}
		for _, h := range p.Harnesses {
			lanes[h.Harness] = [3]string{h.Path, h.AuthHeader, h.AuthFormat}
		}
		format := ""
		if p.Auth != nil {
			format = p.Auth.Format
		}
		sum := sha256.Sum256(mustJSON([]any{p.UID, p.BaseURL, authHeader(p.Auth), format, lanes,
			g.GrantType, g.TokenURL, g.ClientID, g.Scope, g.Audience, g.ClientAuth}))
		if want := hex.EncodeToString(sum[:]); serviceGrantDigest(p) != want {
			t.Errorf("client_auth %q: the digest is not the eleven-element digest of an earlier release", auth)
		}
	}
}

func TestServiceGrant_DigestCoversAssertionAudienceAndTyp(t *testing.T) {
	f := newSvcFix(t)
	key := func(audience, typ string) string {
		return serviceGrantDigest(svcWithGrant(f, func(g *types.ProviderServiceGrant) {
			g.ClientAuth, g.ClientAssertionAudience, g.ClientAssertionTyp = types.ServiceGrantClientAuthPrivateKeyJWT, audience, typ
		}))
	}
	base := key(svcAssertionAudience, "")
	if key("https://idp.example.test/other", "") == base {
		t.Error("changing only the assertion audience left the digest alone")
	}
	if key(svcAssertionAudience, "JWT") == base {
		t.Error("setting the typ left the digest alone")
	}
	if key(svcAssertionAudience, "JWT") == key(svcAssertionAudience, "client-authentication+jwt") {
		t.Error("changing the typ left the digest alone")
	}
}

func svcRecordJSON(rec serviceGrantRecord) []byte {
	rec.TokenURL, rec.ClientID, rec.BaseURL = svcTokenURL, svcClientID, "https://gw.example.test"
	return mustJSON(rec)
}

func TestServiceGrant_ParseRecordByKind(t *testing.T) {
	key := serviceGrantRecord{V: 2, PrivateKey: svcFakePrivateKey, CertificatePEM: "cert", KeyID: "kid", Alg: "RS256", X5TS256: "x5t"}
	staged := key
	staged.StagedPrivateKey, staged.StagedCertificatePEM, staged.StagedKeyID, staged.StagedAlg, staged.StagedX5TS256 =
		svcFakePrivateKey, "cert2", "kid2", "PS256", "x5t2"
	four := staged
	four.StagedX5TS256 = ""
	badStagedAlg := staged
	badStagedAlg.StagedAlg = "HS256"
	withSecret := key
	withSecret.ClientSecret = svcClientSecret
	noCert := key
	noCert.CertificatePEM = ""
	hs := key
	hs.Alg = "HS256"
	v3 := key
	v3.V = 3
	v1Key := serviceGrantRecord{V: 1, ClientSecret: svcClientSecret, PrivateKey: svcFakePrivateKey}
	v1Staged := serviceGrantRecord{V: 1, ClientSecret: svcClientSecret, StagedPrivateKey: svcFakePrivateKey}
	stagedSecret := key
	stagedSecret.StagedClientSecret = svcSecretTwo
	noKeyID := key
	noKeyID.KeyID = ""
	noX5T := key
	noX5T.X5TS256 = ""
	noPrivateKey := key
	noPrivateKey.PrivateKey = ""
	for name, tc := range map[string]struct {
		rec serviceGrantRecord
		ok  bool
	}{
		"v1 secret":                {serviceGrantRecord{V: 1, ClientSecret: svcClientSecret}, true},
		"v1 staged secret":         {serviceGrantRecord{V: 1, ClientSecret: svcClientSecret, StagedClientSecret: svcSecretTwo}, true},
		"v1 with a private key":    {v1Key, false},
		"v1 without a secret":      {serviceGrantRecord{V: 1}, false},
		"v1 with a staged key":     {v1Staged, false},
		"v2 with a staged secret":  {stagedSecret, false},
		"v2 without a key id":      {noKeyID, false},
		"v2 without an x5t":        {noX5T, false},
		"v2 without a private key": {noPrivateKey, false},
		"v2 key":                   {key, true},
		"v2 key with a staged key": {staged, true},
		"v2 with a client secret":  {withSecret, false},
		"v2 without a certificate": {noCert, false},
		"v2 with alg HS256":        {hs, false},
		"v2 with four staged":      {four, false},
		"v2 with a bad staged alg": {badStagedAlg, false},
		"v3":                       {v3, false},
	} {
		rec, ok := parseServiceGrantRecord(svcRecordJSON(tc.rec))
		if ok != tc.ok {
			t.Errorf("%s: parsed ok=%v, want %v", name, ok, tc.ok)
		}
		if ok && rec.isKey() != (tc.rec.V == 2) {
			t.Errorf("%s: isKey = %v", name, rec.isKey())
		}
	}
	rec, _ := parseServiceGrantRecord(svcRecordJSON(key))
	if rec.credential() != svcFakePrivateKey {
		t.Errorf("a key record's credential = %q, want its private key", rec.credential())
	}
}

func TestServiceGrant_MaskValuesByKind(t *testing.T) {
	const stagedPEM = "-----BEGIN PRIVATE KEY-----\nsvc-staged-key-body-0002-abcdefghi\n-----END PRIVATE KEY-----\n"
	v2 := serviceGrantRecord{V: 2, PrivateKey: svcFakePrivateKey, StagedPrivateKey: stagedPEM}
	v1 := serviceGrantRecord{V: 1, ClientSecret: svcClientSecret, StagedClientSecret: svcSecretTwo}
	for name, tc := range map[string]struct {
		rec  serviceGrantRecord
		want []string
	}{
		"v2 key with a staged key": {v2, []string{svcFakePrivateKey, stagedPEM}},
		"v1 secret and staged":     {v1, []string{svcClientSecret, svcSecretTwo}},
	} {
		got := tc.rec.maskValues()
		if len(got) != len(tc.want) {
			t.Errorf("%s: %d mask values, want %d", name, len(got), len(tc.want))
			continue
		}
		for i, w := range tc.want {
			if string(got[i]) != w {
				t.Errorf("%s: mask value %d = %q, want %q", name, i, got[i], w)
			}
		}
	}
}

func TestServiceGrant_ValidateClientAssertionFields(t *testing.T) {
	f := newSvcFix(t)
	jwt := types.ServiceGrantClientAuthPrivateKeyJWT
	for name, tc := range map[string]struct {
		auth, audience, typ string
		ok                  bool
	}{
		"key with an https audience":        {jwt, svcAssertionAudience, "", true},
		"key with typ JWT":                  {jwt, svcAssertionAudience, "JWT", true},
		"key with the explicit typ":         {jwt, svcAssertionAudience, "client-authentication+jwt", true},
		"key without an audience":           {jwt, "", "", false},
		"key with an http audience":         {jwt, "http://idp.example.test/issuer", "", false},
		"key with a 513 character audience": {jwt, "https://idp.example.test/" + strings.Repeat("a", 513-len("https://idp.example.test/")), "", false},
		"key with typ jwt":                  {jwt, svcAssertionAudience, "jwt", false},
		"basic with a typ":                  {types.ServiceGrantClientAuthBasic, "", "JWT", false},
		"basic with an audience":            {types.ServiceGrantClientAuthBasic, svcAssertionAudience, "", false},
		"default method with an audience":   {"", svcAssertionAudience, "", false},
		"post with an audience":             {types.ServiceGrantClientAuthPost, svcAssertionAudience, "", false},
		"client_secret_jwt":                 {"client_secret_jwt", "", "", false},
	} {
		p := svcWithGrant(f, func(g *types.ProviderServiceGrant) {
			g.ClientAuth, g.ClientAssertionAudience, g.ClientAssertionTyp = tc.auth, tc.audience, tc.typ
		})
		if err := validateServiceGrant(p); (err == nil) != tc.ok {
			t.Errorf("%s: validateServiceGrant = %v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestServiceGrant_MintSendsNothingWhenKindAndMethodDisagree(t *testing.T) {
	jwt := types.ServiceGrantClientAuthPrivateKeyJWT
	keyRecord := serviceGrantRecord{V: 2, PrivateKey: svcFakePrivateKey, CertificatePEM: "cert", KeyID: "kid", Alg: "RS256", X5TS256: "x5t"}
	for name, tc := range map[string]struct {
		auth string
		rec  serviceGrantRecord
	}{
		"a key grant with a secret record":      {jwt, serviceGrantRecord{V: 1, ClientSecret: svcClientSecret}},
		"a secret grant with a key record":      {"", keyRecord},
		"a post grant with a key record":        {types.ServiceGrantClientAuthPost, keyRecord},
		"a key grant with a key record":         {jwt, keyRecord},
		"a stored client_secret_jwt":            {"client_secret_jwt", serviceGrantRecord{V: 1, ClientSecret: svcClientSecret}},
		"a stored client_secret_jwt with a key": {"client_secret_jwt", keyRecord},
	} {
		f := newSvcFix(t)
		f.setRow(func(p *types.ModelProvider) {
			g := *p.OIDC.ServiceGrant
			g.ClientAuth = tc.auth
			if tc.auth == jwt {
				g.ClientAssertionAudience = svcAssertionAudience
			}
			o := *p.OIDC
			o.ServiceGrant = &g
			p.OIDC = &o
		})
		f.sec.set(f.secretName(), svcRecordJSON2(f, tc.rec))
		_, err := f.token(serviceGrantTriggerRefresh)
		if se := svcErr(t, err); se.reason != svcReasonUnbound || f.idp.count() != 0 {
			t.Errorf("%s: reason %q with %d requests, want %q and none", name, se.reason, f.idp.count(), svcReasonUnbound)
		}
	}
}

// svcRecordJSON2 is rec written for the fixture row's present destination.
func svcRecordJSON2(f *svcFix, rec serviceGrantRecord) []byte {
	p := f.provider()
	rec.TokenURL, rec.ClientID, rec.BaseURL = p.OIDC.ServiceGrant.TokenURL, p.OIDC.ServiceGrant.ClientID, p.BaseURL
	return mustJSON(rec)
}
