// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package entra

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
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
