// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package awssso

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/test/awsssofake"
)

// seen records every request a handler served: its path, headers and body.
type seen struct {
	mu     sync.Mutex
	reqs   []*http.Request
	bodies map[string][]byte
}

func (s *seen) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Clone(context.Background()))
		if s.bodies == nil {
			s.bodies = map[string][]byte{}
		}
		s.bodies[r.URL.Path] = body
		s.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func fakeClient(t *testing.T) (*awsssofake.Server, *Client, *seen) {
	t.Helper()
	fake, h := awsssofake.NewHandler()
	rec := &seen{}
	srv := httptest.NewServer(rec.wrap(h))
	t.Cleanup(srv.Close)
	return fake, New("us-east-1", srv.URL, 3*time.Second), rec
}

// The device flow against the fake: pending until the person approves, then
// one redeem yields the session, which lists the accounts and roles it reaches.
// With a host AWS key in the environment, no request is signed.
func TestDeviceFlowAgainstFake(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key-id")
	fake, c, rec := fakeClient(t)
	fake.SetAccounts([]awsssofake.Account{
		{AccountID: "222222222222", Roles: []string{"ReadOnly", "DevPower"}},
		{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
	})
	fake.Approve()
	fake.HoldNextDevice()
	ctx := context.Background()
	d, err := c.Start(ctx, "https://acme.awsapps.com/start")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if d.DeviceCode == "" || d.UserCode == "" || d.ClientID == "" || d.ClientSecret == "" || d.Interval != time.Second || d.ExpiresIn != 900*time.Second {
		t.Fatalf("Start = %+v, want a device code, user code, registration, 1s interval and 900s expiry", d)
	}
	if d.VerificationURIComplete == "" || fake.StartURLSeen() != "https://acme.awsapps.com/start" {
		t.Fatalf("verification link %q, portal seen %q", d.VerificationURIComplete, fake.StartURLSeen())
	}
	var reg struct {
		ClientName string   `json:"clientName"`
		ClientType string   `json:"clientType"`
		GrantTypes []string `json:"grantTypes"`
		Scopes     []string `json:"scopes"`
	}
	if err := json.Unmarshal(rec.bodies["/client/register"], &reg); err != nil {
		t.Fatal(err)
	}
	if reg.ClientName != "wardyn" || reg.ClientType != "public" || !slices.Equal(reg.Scopes, []string{"sso:account:access"}) ||
		!slices.Equal(reg.GrantTypes, []string{deviceGrantType, "refresh_token"}) {
		t.Fatalf("register-client body = %+v", reg)
	}
	if _, err := c.Redeem(ctx, d.Registration, d.DeviceCode); KindOf(err) != KindPending {
		t.Fatalf("redeem before approval = %v, want KindPending", err)
	}
	fake.ApproveHeldDevices()
	tok, err := c.Redeem(ctx, d.Registration, d.DeviceCode)
	if err != nil || tok.AccessToken == "" || tok.RefreshToken == "" || tok.ExpiresIn != time.Hour {
		t.Fatalf("redeem after approval = %+v, %v", tok, err)
	}
	if tok.AccessToken != fake.AccessToken() {
		t.Fatal("the redeemed access token is not the one the fake issued")
	}
	accts, err := c.Accounts(ctx, tok.AccessToken)
	if err != nil || len(accts) != 2 || accts[0].ID != "222222222222" || accts[0].Name == "" {
		t.Fatalf("Accounts = %+v, %v", accts, err)
	}
	roles, err := c.Roles(ctx, tok.AccessToken, "222222222222")
	if err != nil || !slices.Equal(roles, []string{"ReadOnly", "DevPower"}) {
		t.Fatalf("Roles = %v, %v", roles, err)
	}
	if _, err := c.Roles(ctx, tok.AccessToken, "999999999999"); KindOf(err) != KindRefused {
		t.Fatalf("roles in an account the session does not reach = %v, want KindRefused", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, r := range rec.reqs {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Security-Token") != "" {
			t.Errorf("%s %s carried a signature with a host AWS key in the environment", r.Method, r.URL.Path)
		}
	}
}

// Each AWS answer the sign-in acts on comes back as its own Kind; anything
// else 4xx is a refusal, and a server error, throttling or no answer at all is
// unreachable.
func TestRedeemErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		want   Kind
	}{
		{"AuthorizationPendingException", 400, KindPending},
		{"SlowDownException", 400, KindSlowDown},
		{"ExpiredTokenException", 400, KindExpired},
		{"AccessDeniedException", 400, KindDenied},
		{"InvalidGrantException", 400, KindInvalidGrant},
		{"InvalidClientException", 401, KindRefused},
		{"UnauthorizedClientException", 400, KindRefused},
		{"InvalidRequestException", 400, KindRefused},
		{"InternalServerException", 500, KindUnreachable},
		{"TooManyRequestsException", 429, KindUnreachable},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-amzn-errortype", tc.code)
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprintf(w, `{"error":"x","error_description":"y"}`)
		}))
		_, err := New("us-east-1", srv.URL, 3*time.Second).Redeem(context.Background(), Registration{ClientID: "id", ClientSecret: "secret"}, "device-code")
		srv.Close()
		if KindOf(err) != tc.want {
			t.Errorf("%s (%d): kind %d (%v), want %d", tc.code, tc.status, KindOf(err), err, tc.want)
		}
		if err != nil && (strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "device-code")) {
			t.Errorf("%s: error text %q carries a request field", tc.code, err)
		}
	}
	t.Run("no answer", func(t *testing.T) {
		// Port 1 refuses the connection: AWS gave no answer at all.
		if _, err := New("us-east-1", "http://127.0.0.1:1", time.Second).Redeem(context.Background(), Registration{}, "d"); KindOf(err) != KindUnreachable {
			t.Fatalf("closed server = %v, want KindUnreachable", err)
		}
	})
	t.Run("a redirect is not followed", func(t *testing.T) {
		var hops int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops++
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}))
		defer srv.Close()
		_, err := New("us-east-1", srv.URL, time.Second).Redeem(context.Background(), Registration{}, "d")
		if err == nil || hops != 1 {
			t.Fatalf("redirect: err %v after %d requests, want an error after 1", err, hops)
		}
	})
}

// Listings follow the portal's pages and stop at MaxEntries.
func TestListingsPage(t *testing.T) {
	const total = MaxEntries + 250
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.Atoi(r.URL.Query().Get("next_token"))
		end := min(start+100, total)
		page := map[string]any{}
		var items []map[string]string
		for i := start; i < end; i++ {
			if r.URL.Path == "/assignment/accounts" {
				items = append(items, map[string]string{"accountId": fmt.Sprintf("%012d", i), "accountName": "a"})
			} else {
				items = append(items, map[string]string{"roleName": fmt.Sprintf("role-%d", i)})
			}
		}
		if r.URL.Path == "/assignment/accounts" {
			page["accountList"] = items
		} else {
			page["roleList"] = items
		}
		if end < total {
			page["nextToken"] = strconv.Itoa(end)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()
	c := New("us-east-1", srv.URL, 3*time.Second)
	accts, err := c.Accounts(context.Background(), "tok")
	if err != nil || len(accts) != MaxEntries || accts[150].ID != fmt.Sprintf("%012d", 150) {
		t.Fatalf("Accounts = %d entries, %v; want %d across pages", len(accts), err, MaxEntries)
	}
	roles, err := c.Roles(context.Background(), "tok", "111111111111")
	if err != nil || len(roles) != MaxEntries || roles[999] != "role-999" {
		t.Fatalf("Roles = %d entries, %v; want %d across pages", len(roles), err, MaxEntries)
	}
}
