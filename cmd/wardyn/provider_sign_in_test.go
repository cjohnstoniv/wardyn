// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// signInServer answers one server sign-in: the POST, then each GET in turn
// from gets, and a choice with 204. It records every choice body, with its
// path, and every GET's path in signInGetPaths.
var signInGetPaths []string

func signInServer(t *testing.T, gets []map[string]any) (*httptest.Server, *[]map[string]string) {
	t.Helper()
	var mu sync.Mutex
	var choices []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == "/api/v1/model-providers/bedrock-prod/sign-in" || r.URL.Path == "/api/v1/components/c-aws/sign-in"):
			_ = json.NewEncoder(w).Encode(map[string]any{"flow": "server", "sign_in_id": "s-1", "state": "waiting",
				"verification_url": "https://device.sso.us-east-1.amazonaws.com/?user_code=ABCD-EFGH", "user_code": "ABCD-EFGH", "interval_seconds": 1})
		case r.Method == http.MethodGet && r.URL.Query().Get("sign_in") == "s-1" && len(gets) > 0:
			signInGetPaths = append(signInGetPaths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(gets[0])
			gets = gets[1:]
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sign-in/choice"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["path"] = r.URL.Path
			choices = append(choices, body)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, `{"error":"unexpected","reason":"unexpected"}`, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &choices
}

func runProviderSignIn(t *testing.T, url string, args ...string) (string, error) {
	t.Helper()
	return runSignIn(t, append([]string{"bedrock-prod", "--url", url, "--token", "tok"}, args...)...)
}

func runSignIn(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := rootCmd()
	root.SetArgs(append([]string{"provider", "sign-in"}, args...))
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	err := root.Execute()
	return out.String(), err
}

// The link and code print at once; --wait asks again until the sign-in ends.
func TestProviderSignIn_PrintsAndWaits(t *testing.T) {
	srv, _ := signInServer(t, []map[string]any{{"state": "waiting", "interval_seconds": 1}, {"state": "done"}})
	out, err := runProviderSignIn(t, srv.URL)
	if err != nil || !strings.Contains(out, "code: ABCD-EFGH") || strings.Contains(out, "signed in") {
		t.Fatalf("without --wait: %q, %v", out, err)
	}
	out, err = runProviderSignIn(t, srv.URL, "--wait")
	if err != nil || !strings.Contains(out, "signed in") {
		t.Fatalf("--wait: %q, %v", out, err)
	}
}

// A choice is printed without --account, and posted with it.
func TestProviderSignIn_Choose(t *testing.T) {
	choose := map[string]any{"state": "choose", "sign_in_id": "s-1", "accounts": []map[string]any{
		{"account_id": "111111111111", "account_name": "prod", "roles": []string{"BedrockRunner"}},
		{"account_id": "222222222222", "account_name": "dev", "roles": []string{"ReadOnly"}},
	}}
	srv, choices := signInServer(t, []map[string]any{choose, choose})
	out, err := runProviderSignIn(t, srv.URL, "--wait")
	if err == nil || !strings.Contains(out, "--account 222222222222 --role ReadOnly") {
		t.Fatalf("choose without --account: %q, %v", out, err)
	}
	out, err = runProviderSignIn(t, srv.URL, "--wait", "--account", "111111111111", "--role", "BedrockRunner")
	if err != nil || !strings.Contains(out, "signed in") {
		t.Fatalf("choose with --account: %q, %v", out, err)
	}
	if len(*choices) != 1 || (*choices)[0]["account_id"] != "111111111111" || (*choices)[0]["role_name"] != "BedrockRunner" || (*choices)[0]["sign_in_id"] != "s-1" {
		t.Fatalf("choices posted = %v", *choices)
	}
}

// An ended sign-in exits non-zero naming its reason.
func TestProviderSignIn_EndedNamesReason(t *testing.T) {
	srv, _ := signInServer(t, []map[string]any{{"state": "denied", "reason": "device_denied"}})
	if _, err := runProviderSignIn(t, srv.URL, "--wait"); err == nil || !strings.Contains(err.Error(), "device_denied") {
		t.Fatalf("denied: %v", err)
	}
	if _, err := runProviderSignIn(t, srv.URL, "--account", "111111111111"); err == nil {
		t.Fatal("--account without --role and --wait was accepted")
	}
}

// --component drives an AWS CLI component's sign-in: the start, the polls and
// the choice all go to the component's door, and done names the pair.
func TestProviderSignIn_Component(t *testing.T) {
	signInGetPaths = nil
	choose := map[string]any{"state": "choose", "sign_in_id": "s-1", "accounts": []map[string]any{
		{"account_id": "111111111111", "account_name": "prod", "roles": []string{"BedrockRunner"}},
		{"account_id": "222222222222", "account_name": "dev", "roles": []string{"ReadOnly"}},
	}}
	srv, choices := signInServer(t, []map[string]any{choose})
	out, err := runSignIn(t, "--component", "c-aws", "--url", srv.URL, "--token", "tok", "--wait", "--account", "222222222222", "--role", "ReadOnly")
	if err != nil || !strings.Contains(out, "code: ABCD-EFGH") || !strings.Contains(out, "signed in") {
		t.Fatalf("--component: %q, %v", out, err)
	}
	if len(signInGetPaths) != 1 || signInGetPaths[0] != "/api/v1/components/c-aws/sign-in" {
		t.Fatalf("polls went to %v, want the component's door", signInGetPaths)
	}
	if len(*choices) != 1 || (*choices)[0]["path"] != "/api/v1/components/c-aws/sign-in/choice" || (*choices)[0]["account_id"] != "222222222222" {
		t.Fatalf("choices posted = %v", *choices)
	}
	srv, _ = signInServer(t, []map[string]any{{"state": "done", "account_id": "111111111111", "role_name": "BedrockRunner"}})
	if out, err := runSignIn(t, "--component", "c-aws", "--url", srv.URL, "--token", "tok", "--wait"); err != nil ||
		!strings.Contains(out, "signed in to account 111111111111 as BedrockRunner") {
		t.Fatalf("done naming the pair: %q, %v", out, err)
	}
	if _, err := runSignIn(t, "bedrock-prod", "--component", "c-aws", "--url", srv.URL, "--token", "tok"); err == nil {
		t.Fatal("a provider id and --component together were accepted")
	}
	srv, _ = signInServer(t, []map[string]any{{"state": "failed", "reason": "aws_refused", "aws_code": "InvalidClientException"}})
	if _, err := runSignIn(t, "--component", "c-aws", "--url", srv.URL, "--token", "tok", "--wait"); err == nil ||
		!strings.Contains(err.Error(), "aws_refused") || !strings.Contains(err.Error(), "InvalidClientException") {
		t.Fatalf("failed with an AWS code: %v", err)
	}
}
