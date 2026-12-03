// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

// The strict intent row of a list source credential stage carries no body hash, which would confirm a guessed
// token; the other list source writes carry theirs. Each route's row is read off the strict recorder.
func TestAuditStrictListSourceCredentialBodyNotHashed(t *testing.T) {
	srv, _, _, _ := newAuthzMatrixServer(t)
	admin := ssoSession(t, "strict-admin", "strict-admin@corp.example", oidc.RoleAdmin)
	const token = "strict-intent-marker-token-0001"
	cases := []struct {
		method, path, route, body string
		hashed                    bool
	}{
		{http.MethodPost, "/api/v1/governance/list-sources/corp-allow/credentials", "/api/v1/governance/list-sources/{name}/credentials",
			`{"token":"` + token + `"}`, false},
		{http.MethodPut, "/api/v1/governance/list-sources/corp-allow", "/api/v1/governance/list-sources/{name}", `{"kind":"https"}`, true},
		{http.MethodDelete, "/api/v1/governance/list-sources/corp-allow", "/api/v1/governance/list-sources/{name}", "", true},
		{http.MethodPut, "/api/v1/governance/list-sources/corp-allow/credential", "/api/v1/governance/list-sources/{name}/credential",
			`{"credential_id":"00000000-0000-0000-0000-000000000001"}`, true},
		{http.MethodDelete, "/api/v1/governance/list-sources/corp-allow/credentials/00000000-0000-0000-0000-000000000001",
			"/api/v1/governance/list-sources/{name}/credentials/{id}", "", true},
	}
	for _, tc := range cases {
		strict := &strictRecorder{}
		srv.cfg.AuditStrict = strict
		_ = doSSO(t, srv, tc.method, tc.path, admin, tc.body)
		intents := strict.snapshot()
		if len(intents) != 1 {
			t.Errorf("%s %s: strict rows = %v, want one intent row", tc.method, tc.route, intents)
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(intents[0].Data, &data); err != nil || data["route"] != tc.route {
			t.Errorf("%s %s: intent data = %s (%v)", tc.method, tc.route, intents[0].Data, err)
			continue
		}
		sum := sha256.Sum256([]byte(tc.body))
		got, has := data["body_sha256"]
		switch {
		case tc.hashed && got != hex.EncodeToString(sum[:]):
			t.Errorf("%s %s: body_sha256 = %v, want the body's hash", tc.method, tc.route, got)
		case !tc.hashed && has:
			t.Errorf("%s %s: the intent row carries body_sha256 %v; a secret body is not hashed", tc.method, tc.route, got)
		}
		if strings.Contains(string(intents[0].Data), token) {
			t.Errorf("%s %s: the intent row carries the token", tc.method, tc.route)
		}
	}
}
