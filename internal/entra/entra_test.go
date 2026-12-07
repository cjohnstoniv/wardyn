// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package entra

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A refused exchange names the status and a recognised OAuth error code; any other code, and the description,
// stay out of the error.
func TestExchangeErrorNamesOnlyARecognisedCode(t *testing.T) {
	const remote = "attacker-chosen text Bearer eyJsecret"
	for _, tc := range []struct{ body, want string }{
		{`{"error":"invalid_client","error_description":"` + remote + `"}`, "answered 401 (invalid_client)"},
		{`{"error":"` + remote + `","error_description":"` + remote + `"}`, "answered 401 (unrecognised)"},
		{`not json ` + remote, "answered 401 (unrecognised)"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(tc.body))
		}))
		authority, _ := url.Parse(srv.URL)
		_, _, err := Exchange(context.Background(), srv.Client(), authority, "tenant-1", "client-1", "scope", "assertion")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "attacker") || strings.Contains(err.Error(), "eyJ") {
			t.Errorf("body %q: error %v, want %q and no remote text", tc.body, err, tc.want)
		}
	}
}

// ExchangeSecret posts the secret in the form body, never in the URL, and returns the token and its life.
func TestExchangeSecretSendsTheSecretInTheBody(t *testing.T) {
	var gotPath, gotQuery string
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotPath, gotQuery, gotForm = r.URL.Path, r.URL.RawQuery, r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
	}))
	defer srv.Close()
	authority, _ := url.Parse(srv.URL)
	tok, ttl, err := ExchangeSecret(context.Background(), srv.Client(), authority, "tenant-1", "client-1", "scope-1", "secret-1")
	if err != nil || tok != "tok" || ttl != time.Hour {
		t.Fatalf("got %q %v %v", tok, ttl, err)
	}
	if gotPath != "/tenant-1/oauth2/v2.0/token" || gotQuery != "" {
		t.Errorf("request URL = %s?%s", gotPath, gotQuery)
	}
	want := map[string]string{"client_id": "client-1", "scope": "scope-1", "grant_type": "client_credentials", "client_secret": "secret-1"}
	if len(gotForm) != len(want) {
		t.Errorf("form = %v", gotForm)
	}
	for k, v := range want {
		if gotForm.Get(k) != v {
			t.Errorf("form %s = %q, want %q", k, gotForm.Get(k), v)
		}
	}
}

// A non-200 answer to either exchange is a *TokenError with the same text as always.
func TestExchangeSecretRefusalIsATokenError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"remote text"}`))
	}))
	defer srv.Close()
	authority, _ := url.Parse(srv.URL)
	for name, call := range map[string]func() error{
		"secret": func() error {
			_, _, err := ExchangeSecret(context.Background(), srv.Client(), authority, "t", "c", "s", "secret-1")
			return err
		},
		"assertion": func() error {
			_, _, err := Exchange(context.Background(), srv.Client(), authority, "t", "c", "s", "assertion-1")
			return err
		},
	} {
		err := call()
		var te *TokenError
		if !errors.As(err, &te) || te.Status != 401 || te.Code != "invalid_client" {
			t.Fatalf("%s: error %v, want a *TokenError 401 invalid_client", name, err)
		}
		if err.Error() != "the Entra token endpoint answered 401 (invalid_client)" || strings.Contains(err.Error(), "remote") {
			t.Errorf("%s: text %q", name, err.Error())
		}
	}
}

// A transport error stays inspectable through %w.
func TestExchangeSecretTransportErrorIsWrapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	authority, _ := url.Parse(srv.URL)
	hc := srv.Client()
	srv.Close()
	_, _, err := ExchangeSecret(context.Background(), hc, authority, "t", "c", "s", "secret-1")
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("error %v does not wrap a *url.Error", err)
	}
}
