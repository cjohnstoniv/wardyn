// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A service grant that authenticates with a signed client assertion: the mint's request, the key's status and setup
// rows, the peer floor on writing the method, and the audit datum that names the providers using it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/cjohnstoniv/wardyn/internal/clientassertion"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var (
	svcKeyOnce sync.Once
	svcKeyVal  clientassertion.Key
	svcKeyErr  error
)

// svcTestKey is one generated key for the whole run, since RSA-3072 generation is slow. Its certificate ends ten days
// after the fixtures' clock starts.
func svcTestKey(t *testing.T) clientassertion.Key {
	t.Helper()
	svcKeyOnce.Do(func() {
		svcKeyVal, svcKeyErr = clientassertion.Generate(clientassertion.AlgRS256, "svc-key-test", adoTestNow, adoTestNow.Add(10*24*time.Hour))
	})
	if svcKeyErr != nil {
		t.Fatalf("generate a service grant key: %v", svcKeyErr)
	}
	return svcKeyVal
}

// svcKeyFix is a fixture whose grant authenticates with the test key (audience and typ as given) and whose record
// holds it.
func svcKeyFix(t *testing.T, audience, typ string) *svcFix {
	t.Helper()
	k := svcTestKey(t)
	f := newSvcFix(t)
	f.setRow(func(p *types.ModelProvider) {
		g := *p.OIDC.ServiceGrant
		g.ClientAuth, g.ClientAssertionAudience, g.ClientAssertionTyp = types.ServiceGrantClientAuthPrivateKeyJWT, audience, typ
		o := *p.OIDC
		o.ServiceGrant = &g
		p.OIDC = &o
	})
	f.sec.set(f.secretName(), svcRecordJSON2(f, serviceGrantRecord{V: 2, PrivateKey: k.PrivatePEM, CertificatePEM: k.CertificatePEM,
		KeyID: k.KeyID, Alg: k.Alg, X5TS256: k.X5TS256}))
	return f
}

// svcAssertionHeader is the decoded header of a compact JWS.
func svcAssertionHeader(t *testing.T, assertion string) map[string]any {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("assertion has %d segments", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	var h map[string]any
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatalf("header json: %v", err)
	}
	return h
}

// svcVerifyAssertion verifies assertion with the key set the record's certificate gives and returns its claims.
func svcVerifyAssertion(t *testing.T, k clientassertion.Key, assertion string) map[string]any {
	t.Helper()
	raw, err := clientassertion.PublicJWKS(k.CertificatePEM, k.KeyID, k.Alg)
	if err != nil {
		t.Fatalf("PublicJWKS: %v", err)
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(raw, &set); err != nil || len(set.Keys) != 1 {
		t.Fatalf("key set: %v (%d keys)", err, len(set.Keys))
	}
	tok, err := jwt.ParseSigned(assertion, []jose.SignatureAlgorithm{jose.SignatureAlgorithm(k.Alg)})
	if err != nil {
		t.Fatalf("ParseSigned: %v", err)
	}
	var claims map[string]any
	if err := tok.Claims(set.Keys[0].Key, &claims); err != nil {
		t.Fatalf("the assertion does not verify with the certificate's key: %v", err)
	}
	return claims
}

func TestServiceGrant_KeyMintSendsASignedAssertion(t *testing.T) {
	k := svcTestKey(t)
	f := svcKeyFix(t, svcAssertionAudience, "")
	f.mustToken(serviceGrantTriggerRefresh)
	req := f.idp.requests()[0]
	if req.Header.Get("Authorization") != "" {
		t.Errorf("a key mint sent an Authorization header: %q", req.Header.Get("Authorization"))
	}
	if req.Form.Get("client_id") != svcClientID || req.Form.Get("client_secret") != "" ||
		req.Form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" ||
		req.Form.Get("grant_type") != types.ServiceGrantTypeClientCreds {
		t.Fatalf("form = %v, want client_id, the assertion type and the assertion, and no secret", req.Form)
	}
	assertion := req.Form.Get("client_assertion")
	claims := svcVerifyAssertion(t, k, assertion)
	if claims["aud"] != svcAssertionAudience || claims["iss"] != svcClientID || claims["sub"] != svcClientID {
		t.Errorf("claims aud/iss/sub = %v/%v/%v", claims["aud"], claims["iss"], claims["sub"])
	}
	h := svcAssertionHeader(t, assertion)
	if h["typ"] != "JWT" || h["kid"] != k.KeyID || h["x5t#S256"] != k.X5TS256 || h["alg"] != k.Alg {
		t.Errorf("header = %v, want typ JWT and the key's kid, x5t#S256 and alg", h)
	}
	rows := f.mintRows()
	if len(rows) != 1 {
		t.Fatalf("mint rows = %d, want 1", len(rows))
	}
	var data map[string]any
	if err := json.Unmarshal(rows[0].Data, &data); err != nil || data["key_id"] != k.KeyID {
		t.Errorf("success row key_id = %v (%v), want %q", data["key_id"], err, k.KeyID)
	}
	if strings.Contains(string(rows[0].Data), assertion) || strings.Contains(string(rows[0].Data), "PRIVATE KEY") {
		t.Error("the mint row carries the assertion or the private key")
	}
}

func TestServiceGrant_KeyMintCarriesTheConfiguredTypAndSignsAnew(t *testing.T) {
	f := svcKeyFix(t, svcAssertionAudience, clientassertion.TypClientAuthentication)
	f.mustToken(serviceGrantTriggerRefresh)
	f.clock.Advance(2 * time.Hour) // the first token has expired
	f.mustToken(serviceGrantTriggerRefresh)
	reqs := f.idp.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	jtis := map[any]bool{}
	for _, r := range reqs {
		a := r.Form.Get("client_assertion")
		if h := svcAssertionHeader(t, a); h["typ"] != clientassertion.TypClientAuthentication {
			t.Errorf("typ = %v, want %s", h["typ"], clientassertion.TypClientAuthentication)
		}
		jtis[svcVerifyAssertion(t, svcTestKey(t), a)["jti"]] = true
	}
	if len(jtis) != 2 {
		t.Errorf("two mints gave %d distinct jti, want 2", len(jtis))
	}
}

func TestServiceGrant_KeyMintWithoutAnAudienceSendsNothing(t *testing.T) {
	f := svcKeyFix(t, "", "")
	_, err := f.token(serviceGrantTriggerRefresh)
	if se := svcErr(t, err); se.reason != svcReasonUnbound || f.idp.count() != 0 {
		t.Errorf("reason %q with %d requests, want %q and none", se.reason, f.idp.count(), svcReasonUnbound)
	}
}

func TestServiceGrant_KeyMintWithAnUnsignableKeySendsNothing(t *testing.T) {
	f := svcKeyFix(t, svcAssertionAudience, "")
	k := svcTestKey(t)
	f.sec.set(f.secretName(), svcRecordJSON2(f, serviceGrantRecord{V: 2, PrivateKey: svcFakePrivateKey, CertificatePEM: k.CertificatePEM,
		KeyID: k.KeyID, Alg: k.Alg, X5TS256: k.X5TS256}))
	_, err := f.token(serviceGrantTriggerRefresh)
	if se := svcErr(t, err); se.reason != svcReasonUnavailable || se.definitive || f.idp.count() != 0 {
		t.Errorf("reason %q definitive=%v with %d requests, want unavailable, not definitive, and none", se.reason, se.definitive, f.idp.count())
	}
	if n := f.srv.svcGrant.permits.Load(); n != 0 {
		t.Errorf("permits held after a refusal that sent nothing = %d, want 0", n)
	}
	if rows := f.mintRows(); len(rows) != 0 {
		t.Errorf("an unsignable key wrote %d mint rows, want none", len(rows))
	}
}

// A request the identity provider refuses leaves a failure row that names the key it was signed with, and not the key.
func TestServiceGrant_KeyMintFailureRowCarriesTheKeyID(t *testing.T) {
	f := svcKeyFix(t, svcAssertionAudience, "")
	f.idp.respond = func(int, svcReq) svcAnswer {
		return svcAnswer{Status: 400, Body: `{"error":"invalid_client"}`}
	}
	ids := f.captureRowIDs()
	if _, err := f.token(serviceGrantTriggerRefresh); err == nil {
		t.Fatal("a refused token request minted a token")
	}
	f.awaitRows(t, ids()...)
	rows := f.mintRows()
	if len(rows) != 1 || rows[0].Outcome != "failure" {
		t.Fatalf("mint rows = %d, want one failure row", len(rows))
	}
	var data map[string]any
	if err := json.Unmarshal(rows[0].Data, &data); err != nil || data["key_id"] != svcTestKey(t).KeyID {
		t.Errorf("failure row key_id = %v (%v), want %q", data["key_id"], err, svcTestKey(t).KeyID)
	}
	if strings.Contains(string(rows[0].Data), "PRIVATE KEY") {
		t.Error("the failure row carries the private key")
	}
}

// svcPeerStore is the fixture's store with a fixed list of database sessions, or a read error.
type svcPeerStore struct {
	*svcStore
	sessions []store.DBClientSession
	err      error
}

func (s *svcPeerStore) DBClientSessions(context.Context) ([]store.DBClientSession, error) {
	return s.sessions, s.err
}

func TestServiceGrant_KeyMethodWriteWaitsForOlderPeers(t *testing.T) {
	jwtGrant := func(f *svcFix, typ string) *types.ModelProviders {
		p := svcWithGrant(f, func(g *types.ProviderServiceGrant) {
			g.ClientAuth, g.ClientAssertionAudience, g.ClientAssertionTyp = types.ServiceGrantClientAuthPrivateKeyJWT, svcAssertionAudience, typ
		})
		return &types.ModelProviders{Providers: []types.ModelProvider{p}}
	}
	stale := []store.DBClientSession{{Label: "wardynd/0.11.2/abc", SameRole: true}}
	for name, tc := range map[string]struct {
		peers  []store.DBClientSession
		err    error
		change func(f *svcFix) (existing, block *types.ModelProviders)
		want   string
	}{
		"adding a key grant, stale peer": {stale, nil, func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
			return &types.ModelProviders{Providers: []types.ModelProvider{f.provider()}}, jwtGrant(f, "")
		}, reasonServiceGrantKeyPeerTooOld},
		"changing only the typ, stale peer": {stale, nil, func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
			return jwtGrant(f, ""), jwtGrant(f, "JWT")
		}, reasonServiceGrantKeyPeerTooOld},
		"an unchanged key grant, stale peer": {stale, nil, func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
			return jwtGrant(f, ""), jwtGrant(f, "")
		}, ""},
		"adding a key grant, unreadable sessions": {nil, errors.New("sessions unreadable"), func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
			return &types.ModelProviders{Providers: []types.ModelProvider{f.provider()}}, jwtGrant(f, "")
		}, reasonServiceGrantKeyPeersUnreadable},
		"adding a key grant, no stale peer": {[]store.DBClientSession{{Label: "wardynd/0.12.0-rc.1/abc", SameRole: true}}, nil,
			func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
				return &types.ModelProviders{Providers: []types.ModelProvider{f.provider()}}, jwtGrant(f, "")
			}, ""},
		"a secret grant, stale peer": {stale, nil, func(f *svcFix) (*types.ModelProviders, *types.ModelProviders) {
			p := &types.ModelProviders{Providers: []types.ModelProvider{f.provider()}}
			return p, p
		}, ""},
	} {
		f := newSvcFix(t)
		f.srv.cfg.Store = &svcPeerStore{svcStore: f.st, sessions: tc.peers, err: tc.err}
		existing, block := tc.change(f)
		_, refusal, err := f.srv.planServiceGrantWrite(context.Background(), existing, block, true, "", "")
		if err != nil {
			t.Errorf("%s: plan error %v", name, err)
			continue
		}
		switch {
		case tc.want == "" && refusal != nil:
			t.Errorf("%s: refused %d %s, want no refusal", name, refusal.status, refusal.reason)
		case tc.want != "" && (refusal == nil || refusal.reason != tc.want || refusal.status != 503):
			t.Errorf("%s: refusal %+v, want 503 %s", name, refusal, tc.want)
		}
	}
}

func TestServiceGrant_KeyStatusAndSetupRow(t *testing.T) {
	k := svcTestKey(t)
	f := svcKeyFix(t, svcAssertionAudience, "")
	notAfter := adoTestNow.Add(10 * 24 * time.Hour)
	if err := f.st.PutServiceGrantSecretMeta(context.Background(), f.uid, store.ServiceGrantSecretMeta{
		ValidUntil: &notAfter,
		Key:        &store.ServiceGrantKeyMeta{KeyID: k.KeyID, Alg: k.Alg, X5TS256: k.X5TS256, CertificatePEM: k.CertificatePEM},
	}); err != nil {
		t.Fatalf("write the meta: %v", err)
	}
	st := f.grantStatus()
	if st.Key == nil || st.Key.KeyID != k.KeyID || st.Key.Expiry != serviceGrantSecretExpiring || len(st.Key.JWKS) == 0 ||
		st.Key.NotBefore.IsZero() || st.Key.NotAfter.IsZero() || !st.Key.NotAfter.Equal(k.NotAfter.UTC().Truncate(time.Second)) {
		t.Fatalf("status key = %+v, want the key with jwks, dates and expiry %q", st.Key, serviceGrantSecretExpiring)
	}
	if st.StagedKey != nil || st.Staged != nil || st.ClientSecretValidUntil != nil || st.ClientSecretExpiry != "" {
		t.Errorf("a key grant's status carries secret fields: %+v", st)
	}
	p := f.provider()
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{p}}}
	checks := f.srv.serviceGrantSecretExpiryChecks(context.Background(), sc, []SetupModelProvider{{ID: p.ID}})
	if len(checks) != 1 || checks[0].Status != "warn" || checks[0].Blocking || !strings.HasPrefix(checks[0].Label, "Service grant signing key: ") ||
		!strings.Contains(checks[0].Fix, "/service-grant/key") {
		t.Errorf("setup rows = %+v, want one non-blocking warn labelled as the signing key", checks)
	}
}

func TestServiceGrant_ModelProviderWriteNamesKeyGrants(t *testing.T) {
	f := svcKeyFix(t, svcAssertionAudience, "")
	secret := newSvcFix(t)
	keyed := &types.ModelProviders{Providers: []types.ModelProvider{f.provider()}}
	plain := &types.ModelProviders{Providers: []types.ModelProvider{secret.provider()}}
	data := modelProviderAuditData(types.ModelProviders{}, *keyed)
	if got, _ := data["service_grant_key"].([]string); len(got) != 1 || got[0] != keyed.Providers[0].ID {
		t.Errorf("service_grant_key = %v, want the key grant's provider", data["service_grant_key"])
	}
	data = modelProviderAuditData(*keyed, *plain)
	if _, named := data["service_grant_key"]; named {
		t.Error("a secret grant is named in service_grant_key")
	}
	if _, named := data["service_grant"]; !named {
		t.Error("a secret grant is no longer named in service_grant")
	}
}
