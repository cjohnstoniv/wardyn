// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v88/github"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ghProviderText is text a GitHub answer (or a proxy in the way) words itself; no log line may carry it.
const ghProviderText = "provider-text-5c1e echoing ghs_secretish"

// TestGitHubErrClass_ClosedSet: each kind of failed GitHub call is named by one of the closed classes with GitHub's
// status, and neither carries the error's own text.
func TestGitHubErrClass_ClosedSet(t *testing.T) {
	resp := func(code int) *http.Response {
		return &http.Response{StatusCode: code, Request: &http.Request{Method: http.MethodDelete, URL: &url.URL{}}}
	}
	cases := []struct {
		name   string
		err    error
		class  string
		status int
	}{
		{"a github answer", fmt.Errorf("broker: revoke installation token: %w", &gh.ErrorResponse{Response: resp(502), Message: ghProviderText}), "github_status", 502},
		{"a github answer with no response", &gh.ErrorResponse{Message: ghProviderText}, "github_status", 0},
		{"a rate limit", &gh.RateLimitError{Response: resp(403), Message: ghProviderText}, "github_rate_limited", 403},
		{"a secondary rate limit", &gh.AbuseRateLimitError{Response: resp(429), Message: ghProviderText}, "github_secondary_rate_limited", 429},
		{"a refused redirect", &url.Error{Op: "Delete", URL: "https://elsewhere/" + ghProviderText, Err: errGitHubRedirect}, "redirect_refused", 0},
		{"a timeout", fmt.Errorf("%s: %w", ghProviderText, context.DeadlineExceeded), "timeout", 0},
		{"a cancel", fmt.Errorf("%s: %w", ghProviderText, context.Canceled), "canceled", 0},
		{"a transport failure", &url.Error{Op: "Delete", URL: "https://api.github.com/", Err: errors.New(ghProviderText)}, "transport", 0},
		{"anything else", errors.New(ghProviderText), "other", 0},
	}
	for _, c := range cases {
		class, status := githubErrClass(c.err)
		if class != c.class || status != c.status {
			t.Errorf("%s: class %q status %d, want %q %d", c.name, class, status, c.class, c.status)
		}
		if strings.Contains(class, "provider-text") {
			t.Errorf("%s: class %q carries the error's text", c.name, class)
		}
	}
}

// TestDiscardMinted_LogsNoProviderText: a hand-back GitHub refuses with its own message and errors is logged by its
// class and status, and the log carries none of GitHub's text.
func TestDiscardMinted_LogsNoProviderText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `{"message":%q,"errors":[{"resource":"x","code":"custom","message":%q}]}`, ghProviderText, ghProviderText)
	}))
	defer srv.Close()
	logs := captureLog(t)
	b := &Broker{github: newTestGitHubMinter(t, srv.URL+"/", 5*time.Second)}
	b.discardMinted(context.Background(), uuid.New(), uuid.New(), Minted{Kind: types.GrantGitHubToken, Token: "ghs_discarded", JTI: "jti-d"})
	out := logs.String()
	if !strings.Contains(out, "could not be revoked") || !strings.Contains(out, "class=github_status") || !strings.Contains(out, "status=502") {
		t.Fatalf("log = %q, want the failed hand-back with class github_status and status 502", out)
	}
	if strings.Contains(out, "provider-text") || strings.Contains(out, "ghs_") {
		t.Fatalf("log carries GitHub's text or a token: %q", out)
	}
}
