// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package entra is the Entra ID exchange of an Azure workload identity: the projected service-account token,
// trusted by a federated credential, is exchanged for an access token. The Key Vault store and the proxy image
// proof's registry reads both make it. It imports the standard library only.
package entra

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxResponseBytes bounds a token endpoint's answer.
const maxResponseBytes = 1 << 20

// Assertion is the projected token read from file, trimmed. An empty one is refused.
func Assertion(b []byte, file string) (string, error) {
	assertion := strings.TrimSpace(string(b))
	if assertion == "" {
		return "", fmt.Errorf("the federated token file %s is empty", file)
	}
	return assertion, nil
}

// TokenRequest is the documented client-credentials request with a federated credential: assertion exchanged at
// the tenant's token endpoint on authority for scope.
func TokenRequest(ctx context.Context, authority *url.URL, tenant, clientID, scope, assertion string) (*http.Request, error) {
	form := url.Values{
		"client_id":             {clientID},
		"scope":                 {scope},
		"grant_type":            {"client_credentials"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {assertion},
	}
	u := authority.JoinPath(tenant, "oauth2", "v2.0", "token").String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, err
}

// knownErrors are the OAuth error codes an Exchange error names; any other code, and every description, is the
// remote's own text and never copied.
var knownErrors = map[string]bool{"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true}

// SecretTokenRequest is the documented client-credentials request with a client secret. The secret travels in
// the form body, never in the URL.
func SecretTokenRequest(ctx context.Context, authority *url.URL, tenant, clientID, scope, secret string) (*http.Request, error) {
	form := url.Values{
		"client_id":     {clientID},
		"scope":         {scope},
		"grant_type":    {"client_credentials"},
		"client_secret": {secret},
	}
	u := authority.JoinPath(tenant, "oauth2", "v2.0", "token").String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, err
}

// TokenError is a token endpoint's non-200 answer: its status and a recognised OAuth error code, or
// "unrecognised". It never holds the remote's own text.
type TokenError struct {
	Status int
	Code   string
}

func (e *TokenError) Error() string {
	return fmt.Sprintf("the Entra token endpoint answered %d (%s)", e.Status, e.Code)
}

// Exchange makes one TokenRequest through hc, following no redirect, and returns the access token and how long
// it lives. An error names the answer's status and a recognised OAuth error code, never a token or the
// remote's text.
func Exchange(ctx context.Context, hc *http.Client, authority *url.URL, tenant, clientID, scope, assertion string) (string, time.Duration, error) {
	req, err := TokenRequest(ctx, authority, tenant, clientID, scope, assertion)
	if err != nil {
		return "", 0, err
	}
	return do(hc, req)
}

// ExchangeSecret makes one SecretTokenRequest through hc, following no redirect. A non-200 answer is a
// *TokenError; a transport error is wrapped with %w so a caller can classify it.
func ExchangeSecret(ctx context.Context, hc *http.Client, authority *url.URL, tenant, clientID, scope, secret string) (string, time.Duration, error) {
	req, err := SecretTokenRequest(ctx, authority, tenant, clientID, scope, secret)
	if err != nil {
		return "", 0, err
	}
	return do(hc, req)
}

// ErrNoUsableToken is a 200 answer that holds no access token this package will hand on: its body is not the
// expected JSON, or the token is not a valid HTTP header value, or expires_in is not a lifetime.
var ErrNoUsableToken = errors.New("the Entra token endpoint returned no usable access token")

// maxLifetimeSeconds is the longest expires_in a time.Duration can hold.
const maxLifetimeSeconds = int64(math.MaxInt64 / int64(time.Second))

// transportError is a failure to reach, or to finish reading, the token endpoint. Its text is fixed apart from a
// kind word, because the wrapped error can carry text the remote chose; Unwrap keeps errors.Is and errors.As (a
// timeout, a certificate failure) working for a caller that classifies it.
type transportError struct{ err error }

func (e *transportError) Error() string {
	return "the Entra token endpoint could not be reached or read (" + e.kind() + ")"
}
func (e *transportError) Unwrap() error { return e.err }

// kind names what failed in words fixed here, derived from the wrapped error's type and never its text.
func (e *transportError) kind() string {
	var (
		netErr      net.Error
		unknownAuth x509.UnknownAuthorityError
		hostname    x509.HostnameError
		invalid     x509.CertificateInvalidError
		verify      *tls.CertificateVerificationError
	)
	switch {
	case errors.Is(e.err, context.DeadlineExceeded), errors.As(e.err, &netErr) && netErr.Timeout():
		return "timed out"
	case errors.As(e.err, &unknownAuth), errors.As(e.err, &hostname), errors.As(e.err, &invalid), errors.As(e.err, &verify):
		return "certificate not trusted"
	}
	return "connection failed"
}

func do(hc *http.Client, req *http.Request) (string, time.Duration, error) {
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, &transportError{err}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1)) // one byte over the cap shows an oversize answer
	if readErr == nil {
		readErr = req.Context().Err() // a body that ended after the caller gave up is not an answer
	}
	var r struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
		Error       string          `json:"error"`
	}
	oversize := len(body) > maxResponseBytes
	if oversize {
		body = body[:maxResponseBytes]
	}
	decodeErr := json.Unmarshal(body, &r)
	if resp.StatusCode != http.StatusOK {
		code := r.Error
		if !knownErrors[code] {
			code = "unrecognised"
		}
		return "", 0, &TokenError{Status: resp.StatusCode, Code: code}
	}
	if readErr != nil {
		// The headers said 200 but the body did not arrive: a transport failure, such as a deadline, not a bad answer.
		return "", 0, &transportError{readErr}
	}
	secs, err := strconv.ParseInt(strings.Trim(string(r.ExpiresIn), `"`), 10, 64)
	if oversize || decodeErr != nil || !headerSafe(r.AccessToken) || err != nil || secs <= 0 || secs > maxLifetimeSeconds {
		return "", 0, ErrNoUsableToken
	}
	return r.AccessToken, time.Duration(secs) * time.Second, nil
}

// headerSafe reports whether tok is non-empty printable ASCII with no space, so it can be an HTTP header value.
func headerSafe(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] <= ' ' || tok[i] > '~' {
			return false
		}
	}
	return true
}
