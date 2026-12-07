// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package entra is the Entra ID exchange of an Azure workload identity: the projected service-account token,
// trusted by a federated credential, is exchanged for an access token. The Key Vault store and the proxy image
// proof's registry reads both make it. It imports the standard library only.
package entra

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

func do(hc *http.Client, req *http.Request) (string, time.Duration, error) {
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("the Entra token endpoint: %w", err)
	}
	defer resp.Body.Close()
	var r struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
		Error       string          `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&r)
	if resp.StatusCode != http.StatusOK {
		code := r.Error
		if !knownErrors[code] {
			code = "unrecognised"
		}
		return "", 0, &TokenError{Status: resp.StatusCode, Code: code}
	}
	secs, err := strconv.Atoi(strings.Trim(string(r.ExpiresIn), `"`))
	if r.AccessToken == "" || err != nil || secs <= 0 {
		return "", 0, fmt.Errorf("the Entra token endpoint returned no usable access token")
	}
	return r.AccessToken, time.Duration(secs) * time.Second, nil
}
