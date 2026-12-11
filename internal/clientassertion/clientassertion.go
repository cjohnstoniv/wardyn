// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package clientassertion makes the key a model provider's service grant authenticates with
// (private_key_jwt: OpenID Connect client authentication, RFC 7523) and signs one short-lived
// client assertion per token request. It imports the standard library, go-jose and uuid only.
package clientassertion

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
	"unicode/utf8"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
)

// The signing algorithms a grant key may use. HMAC algorithms are a shared-secret method and are
// never offered.
const (
	AlgRS256 = "RS256"
	AlgPS256 = "PS256"
)

// Type is the client_assertion_type form value that announces a signed JWT assertion.
const Type = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

// The assertion header types a grant may send.
const (
	TypJWT                  = "JWT"
	TypClientAuthentication = "client-authentication+jwt"
)

// Lifetime is how long one assertion stays valid.
const Lifetime = 120 * time.Second

// MinValidity and MaxValidity bound how long a generated key's certificate may last.
const (
	MinValidity = 24 * time.Hour
	MaxValidity = 1095 * 24 * time.Hour
)

const (
	rsaBits       = 3072
	maxCommonName = 64
	certBackdate  = 5 * time.Minute
)

// Key is a generated grant key. PrivatePEM is the only secret field; the rest is the public half
// the operator registers with the authority.
type Key struct {
	PrivatePEM     string
	KeyID          string
	Alg            string
	CertificatePEM string
	X5TS256        string
	NotAfter       time.Time
}

// ValidAlg reports whether alg is a signing algorithm a grant key may use.
func ValidAlg(alg string) bool {
	return alg == AlgRS256 || alg == AlgPS256
}

// ValidTyp reports whether typ is an assertion header type a grant may send.
func ValidTyp(typ string) bool {
	return typ == TypJWT || typ == TypClientAuthentication
}

// ParseCertificate parses a PEM text holding one CERTIFICATE block.
func ParseCertificate(certificatePEM string) (*x509.Certificate, error) {
	block, rest := pem.Decode([]byte(certificatePEM))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("clientassertion: not a PEM certificate")
	}
	if extra, _ := pem.Decode(rest); extra != nil {
		return nil, errors.New("clientassertion: more than one PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("clientassertion: parse certificate: %w", err)
	}
	return cert, nil
}

// Generate makes an RSA-3072 key and a self-signed certificate around its public half. The
// certificate lasts until notAfter, which must lie within [now+MinValidity, now+MaxValidity].
func Generate(alg, commonName string, now, notAfter time.Time) (Key, error) {
	if !ValidAlg(alg) {
		return Key{}, fmt.Errorf("clientassertion: unsupported alg %q", alg)
	}
	if notAfter.Before(now.Add(MinValidity)) || notAfter.After(now.Add(MaxValidity)) {
		return Key{}, errors.New("clientassertion: notAfter is outside the allowed validity")
	}
	priv, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: generate key: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: marshal key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cutCommonName(commonName)},
		NotBefore:             now.Add(-certBackdate),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: create certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: parse certificate: %w", err)
	}
	thumb, err := (&jose.JSONWebKey{Key: &priv.PublicKey}).Thumbprint(crypto.SHA256)
	if err != nil {
		return Key{}, fmt.Errorf("clientassertion: thumbprint: %w", err)
	}
	x5t := sha256.Sum256(certDER)
	return Key{
		PrivatePEM:     string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})),
		KeyID:          base64.RawURLEncoding.EncodeToString(thumb),
		Alg:            alg,
		CertificatePEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})),
		X5TS256:        base64.RawURLEncoding.EncodeToString(x5t[:]),
		NotAfter:       cert.NotAfter,
	}, nil
}

// cutCommonName cuts a certificate common name to 64 bytes without splitting a character.
func cutCommonName(cn string) string {
	if len(cn) <= maxCommonName {
		return cn
	}
	n := maxCommonName
	for n > 0 && !utf8.RuneStart(cn[n]) {
		n--
	}
	return cn[:n]
}

// assertionClaims is the claim set of one assertion. The audience is one JSON string, not an
// array, because some authorities refuse the array form.
type assertionClaims struct {
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	Audience  string `json:"aud"`
	ID        string `json:"jti"`
	IssuedAt  int64  `json:"iat"`
	NotBefore int64  `json:"nbf"`
	Expiry    int64  `json:"exp"`
}

// Sign signs one client assertion for clientID, addressed to audience, valid for Lifetime from now.
// Every call carries a fresh jti.
func Sign(privatePEM, alg, typ, keyID, x5tS256, clientID, audience string, now time.Time) (string, error) {
	if !ValidAlg(alg) {
		return "", fmt.Errorf("clientassertion: unsupported alg %q", alg)
	}
	if !ValidTyp(typ) {
		return "", fmt.Errorf("clientassertion: unsupported typ %q", typ)
	}
	if keyID == "" || x5tS256 == "" || clientID == "" || audience == "" {
		return "", errors.New("clientassertion: key id, x5t#S256, client id and audience are required")
	}
	block, _ := pem.Decode([]byte(privatePEM))
	if block == nil || block.Type != "PRIVATE KEY" {
		return "", errors.New("clientassertion: not a PKCS #8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("clientassertion: parse private key: %w", err)
	}
	k, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return "", errors.New("clientassertion: the private key is not RSA")
	}
	if k.N.BitLen() < rsaBits {
		return "", fmt.Errorf("clientassertion: the RSA key is under %d bits", rsaBits)
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.SignatureAlgorithm(alg), Key: k},
		(&jose.SignerOptions{}).WithType(jose.ContentType(typ)).WithHeader("kid", keyID).WithHeader("x5t#S256", x5tS256),
	)
	if err != nil {
		return "", fmt.Errorf("clientassertion: new signer: %w", err)
	}
	token, err := jwt.Signed(signer).Claims(assertionClaims{
		Issuer:    clientID,
		Subject:   clientID,
		Audience:  audience,
		ID:        uuid.NewString(),
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		Expiry:    now.Add(Lifetime).Unix(),
	}).Serialize()
	if err != nil {
		return "", fmt.Errorf("clientassertion: sign: %w", err)
	}
	return token, nil
}

// PublicJWKS renders the certificate's public key as a one-key JWK set, for an authority that
// takes a key set instead of a certificate.
func PublicJWKS(certificatePEM, keyID, alg string) ([]byte, error) {
	if !ValidAlg(alg) {
		return nil, fmt.Errorf("clientassertion: unsupported alg %q", alg)
	}
	cert, err := ParseCertificate(certificatePEM)
	if err != nil {
		return nil, err
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("clientassertion: the certificate key is not RSA")
	}
	x5t := sha256.Sum256(cert.Raw)
	return json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key:                         pub,
		KeyID:                       keyID,
		Algorithm:                   alg,
		Use:                         "sig",
		Certificates:                []*x509.Certificate{cert},
		CertificateThumbprintSHA256: x5t[:],
	}}})
}
