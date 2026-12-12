// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package clientassertion

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	testClientID = "11111111-2222-3333-4444-555555555555"
	testAudience = "https://login.example.test/tenant/oauth2/v2.0/token"
)

var (
	fixtureMu   sync.Mutex
	fixtureKeys = map[string]Key{}
	fixtureNow  = time.Now().UTC().Truncate(time.Second)
)

// fixtureKey generates one key per alg for the whole test run, since RSA-3072 generation is slow.
func fixtureKey(t *testing.T, alg string) Key {
	t.Helper()
	fixtureMu.Lock()
	defer fixtureMu.Unlock()
	if k, ok := fixtureKeys[alg]; ok {
		return k
	}
	cn := strings.Repeat("c", 100)
	k, err := Generate(alg, cn, fixtureNow, fixtureNow.Add(365*24*time.Hour))
	if err != nil {
		t.Fatalf("Generate(%s): %v", alg, err)
	}
	fixtureKeys[alg] = k
	return k
}

func signFixture(t *testing.T, k Key, typ string) string {
	t.Helper()
	tok, err := Sign(k.PrivatePEM, k.Alg, typ, k.KeyID, k.X5TS256, testClientID, testAudience, fixtureNow)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func rawSegment(t *testing.T, tok string, i int) []byte {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d segments", len(parts))
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[i])
	if err != nil {
		t.Fatalf("segment %d: %v", i, err)
	}
	return b
}

func TestSignVerifiesWithPublicJWKS(t *testing.T) {
	for _, alg := range []string{AlgRS256, AlgPS256} {
		t.Run(alg, func(t *testing.T) {
			k := fixtureKey(t, alg)
			raw, err := PublicJWKS(k.CertificatePEM, k.KeyID, k.Alg)
			if err != nil {
				t.Fatalf("PublicJWKS: %v", err)
			}
			var set jose.JSONWebKeySet
			if err := json.Unmarshal(raw, &set); err != nil {
				t.Fatalf("unmarshal jwks: %v", err)
			}
			if len(set.Keys) != 1 {
				t.Fatalf("jwks holds %d keys, want 1", len(set.Keys))
			}
			jwk := set.Keys[0]
			if jwk.KeyID != k.KeyID || jwk.Algorithm != alg || jwk.Use != "sig" {
				t.Fatalf("jwk kid/alg/use = %q/%q/%q", jwk.KeyID, jwk.Algorithm, jwk.Use)
			}
			if len(jwk.Certificates) != 1 || len(jwk.CertificateThumbprintSHA256) != sha256.Size {
				t.Fatalf("jwk certificates %d, x5t#S256 %d bytes", len(jwk.Certificates), len(jwk.CertificateThumbprintSHA256))
			}
			tok, err := jwt.ParseSigned(signFixture(t, k, TypJWT), []jose.SignatureAlgorithm{jose.SignatureAlgorithm(alg)})
			if err != nil {
				t.Fatalf("ParseSigned: %v", err)
			}
			var got map[string]any
			if err := tok.Claims(jwk.Key, &got); err != nil {
				t.Fatalf("signature does not verify: %v", err)
			}
			if got["iss"] != testClientID || got["sub"] != testClientID {
				t.Fatalf("iss/sub = %v/%v", got["iss"], got["sub"])
			}
		})
	}
}

func TestHeaderCarriesExactlyFourFields(t *testing.T) {
	for _, typ := range []string{TypJWT, TypClientAuthentication} {
		k := fixtureKey(t, AlgRS256)
		var hdr map[string]any
		if err := json.Unmarshal(rawSegment(t, signFixture(t, k, typ), 0), &hdr); err != nil {
			t.Fatalf("header json: %v", err)
		}
		keys := make([]string, 0, len(hdr))
		for name := range hdr {
			keys = append(keys, name)
		}
		sort.Strings(keys)
		if want := []string{"alg", "kid", "typ", "x5t#S256"}; !reflect.DeepEqual(keys, want) {
			t.Fatalf("header fields = %v, want %v", keys, want)
		}
		if hdr["typ"] != typ || hdr["alg"] != AlgRS256 || hdr["kid"] != k.KeyID || hdr["x5t#S256"] != k.X5TS256 {
			t.Fatalf("header values = %v", hdr)
		}
	}
}

func TestSignRefusesBadTyp(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	for _, typ := range []string{"", "jwt", "at+jwt"} {
		if _, err := Sign(k.PrivatePEM, k.Alg, typ, k.KeyID, k.X5TS256, testClientID, testAudience, fixtureNow); err == nil {
			t.Fatalf("Sign accepted typ %q", typ)
		}
	}
	if ValidTyp("") || ValidTyp("jwt") || !ValidTyp(TypJWT) || !ValidTyp(TypClientAuthentication) {
		t.Fatal("ValidTyp wrong")
	}
}

func TestSignRefusesEmptyFields(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	cases := map[string][4]string{
		"keyID":    {"", k.X5TS256, testClientID, testAudience},
		"x5t":      {k.KeyID, "", testClientID, testAudience},
		"clientID": {k.KeyID, k.X5TS256, "", testAudience},
		"audience": {k.KeyID, k.X5TS256, testClientID, ""},
	}
	for name, c := range cases {
		if _, err := Sign(k.PrivatePEM, k.Alg, TypJWT, c[0], c[1], c[2], c[3], fixtureNow); err == nil {
			t.Fatalf("Sign accepted an empty %s", name)
		}
	}
}

func TestParseCertificate(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	cert, err := ParseCertificate(k.CertificatePEM)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	if _, ok := cert.PublicKey.(*rsa.PublicKey); !ok {
		t.Fatalf("certificate key is %T", cert.PublicKey)
	}
	if _, err := ParseCertificate(k.PrivatePEM); err == nil {
		t.Fatal("ParseCertificate accepted a PRIVATE KEY block")
	}
	if _, err := ParseCertificate(k.CertificatePEM + k.CertificatePEM); err == nil {
		t.Fatal("ParseCertificate accepted two blocks")
	}
	if _, err := ParseCertificate(k.CertificatePEM + "trailing text"); err == nil {
		t.Fatal("ParseCertificate accepted text after the block")
	}
	if _, err := ParseCertificate(k.CertificatePEM + "\n \n"); err != nil {
		t.Fatalf("ParseCertificate refused trailing whitespace: %v", err)
	}
	if _, err := ParseCertificate("not pem"); err == nil {
		t.Fatal("ParseCertificate accepted non-PEM text")
	}
}

func TestClaimsShape(t *testing.T) {
	k := fixtureKey(t, AlgPS256)
	raw := rawSegment(t, signFixture(t, k, TypJWT), 1)
	if !strings.Contains(string(raw), `"aud":"`+testAudience+`"`) {
		t.Fatalf("aud is not one JSON string: %s", raw)
	}
	var c struct {
		Iat int64 `json:"iat"`
		Nbf int64 `json:"nbf"`
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("claims json: %v", err)
	}
	if c.Exp-c.Iat != 120 || c.Iat != fixtureNow.Unix() || c.Nbf != c.Iat {
		t.Fatalf("iat/nbf/exp = %d/%d/%d", c.Iat, c.Nbf, c.Exp)
	}
}

func TestJTIIsFreshPerSign(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		var c struct {
			JTI string `json:"jti"`
		}
		if err := json.Unmarshal(rawSegment(t, signFixture(t, k, TypJWT), 1), &c); err != nil {
			t.Fatalf("claims json: %v", err)
		}
		if c.JTI == "" {
			t.Fatal("empty jti")
		}
		seen[c.JTI] = true
	}
	if len(seen) != 200 {
		t.Fatalf("200 signs gave %d distinct jti", len(seen))
	}
}

func TestSignRefusesBadAlgAndKeys(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	for _, alg := range []string{"none", "HS256", "ES256", "RS384", "RS512", "PS384", "PS512", "EdDSA", ""} {
		if ValidAlg(alg) {
			t.Fatalf("ValidAlg(%q) is true", alg)
		}
		if _, err := Sign(k.PrivatePEM, alg, TypJWT, k.KeyID, k.X5TS256, testClientID, testAudience, fixtureNow); err == nil {
			t.Fatalf("Sign accepted alg %q", alg)
		}
		if _, err := Generate(alg, "x", fixtureNow, fixtureNow.Add(48*time.Hour)); err == nil {
			t.Fatalf("Generate accepted alg %q", alg)
		}
		if _, err := PublicJWKS(k.CertificatePEM, k.KeyID, alg); err == nil {
			t.Fatalf("PublicJWKS accepted alg %q", alg)
		}
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if _, err := Sign(ecPEM, AlgRS256, TypJWT, k.KeyID, k.X5TS256, testClientID, testAudience, fixtureNow); err == nil {
		t.Fatal("Sign accepted a P-256 key")
	}
	small, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err = x509.MarshalPKCS8PrivateKey(small)
	if err != nil {
		t.Fatal(err)
	}
	smallPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if _, err := Sign(smallPEM, AlgRS256, TypJWT, k.KeyID, k.X5TS256, testClientID, testAudience, fixtureNow); err == nil {
		t.Fatal("Sign accepted a 2048-bit key")
	}
}

func TestGenerateRefusesBadInput(t *testing.T) {
	if _, err := Generate("ES256", "x", fixtureNow, fixtureNow.Add(48*time.Hour)); err == nil {
		t.Fatal("Generate accepted ES256")
	}
	if _, err := Generate(AlgRS256, "x", fixtureNow, fixtureNow.Add(time.Hour)); err == nil {
		t.Fatal("Generate accepted a validity of one hour")
	}
	if _, err := Generate(AlgRS256, "x", fixtureNow, fixtureNow.Add(1096*24*time.Hour)); err == nil {
		t.Fatal("Generate accepted a validity of 1096 days")
	}
}

func TestGeneratedCertificate(t *testing.T) {
	k := fixtureKey(t, AlgRS256)
	cert, err := ParseCertificate(k.CertificatePEM)
	if err != nil {
		t.Fatal(err)
	}
	if want := fixtureNow.Add(365 * 24 * time.Hour).Truncate(time.Second); !cert.NotAfter.Equal(want) || !k.NotAfter.Equal(want) {
		t.Fatalf("NotAfter cert %v key %v, want %v", cert.NotAfter, k.NotAfter, want)
	}
	if want := fixtureNow.Add(-5 * time.Minute); !cert.NotBefore.Equal(want) {
		t.Fatalf("NotBefore %v, want %v", cert.NotBefore, want)
	}
	if len(cert.Subject.CommonName) != 64 {
		t.Fatalf("CN is %d bytes, want 64", len(cert.Subject.CommonName))
	}
	if cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Fatalf("certificate constraints: ca=%v valid=%v usage=%v", cert.IsCA, cert.BasicConstraintsValid, cert.KeyUsage)
	}
	if cert.SerialNumber.Sign() <= 0 || cert.SerialNumber.BitLen() > 128 {
		t.Fatalf("serial %v", cert.SerialNumber)
	}
	x5t := sha256.Sum256(cert.Raw)
	if k.X5TS256 != base64.RawURLEncoding.EncodeToString(x5t[:]) {
		t.Fatal("x5t#S256 is not sha256 of the certificate DER")
	}
	block, _ := pem.Decode([]byte(k.PrivatePEM))
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatal("private key is not a PKCS #8 PRIVATE KEY block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	priv, ok := parsed.(*rsa.PrivateKey)
	if !ok || priv.N.BitLen() != 3072 {
		t.Fatalf("private key %T bits ok=%v", parsed, ok)
	}
	thumb, err := (&jose.JSONWebKey{Key: &priv.PublicKey}).Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if k.KeyID != base64.RawURLEncoding.EncodeToString(thumb) {
		t.Fatal("key id is not the RFC 7638 thumbprint of the public key")
	}
}

func TestCutCommonNameKeepsCharacters(t *testing.T) {
	got := cutCommonName(strings.Repeat("a", 63) + "é")
	if got != strings.Repeat("a", 63) {
		t.Fatalf("cut split a character: %q", got)
	}
}
