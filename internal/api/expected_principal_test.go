// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The guard reads the principal humanOrAdminAuth installed, so it must run after it: in local mode the
// operator is "local:test", and a draft composed under that person passes while one composed under the
// pre-auth fallback ("admin-token") is refused. With the guard ahead of auth, every console write in
// local or SSO mode would be refused, because only the fallback is visible there.
func TestExpectedPrincipalGuardRunsAfterAuth(t *testing.T) {
	srv, _, _ := govEscapeFixture(t, &capStore{})
	cfg := srv.cfg
	cfg.OIDC = nil
	cfg.LocalMode = true
	cfg.LocalOperator = "local:test"
	cfg.LocalLoopback = true
	h := panicFails(t, New(cfg).Handler())
	post := func(who string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", strings.NewReader(`{"agent":"claude-code","task":"t"}`))
		r.Header.Set(expectedPrincipalHeader, url.PathEscape(who))
		r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post("local:test"); w.Code != http.StatusCreated {
		t.Errorf("a draft under the signed-in operator = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	if w := post(adminTokenPrincipal); w.Code != http.StatusPreconditionFailed || errorReason(w) != reasonExpectedPrincipalMismatch {
		t.Errorf("a draft under the fallback principal = %d %q, want 412 expected_principal_mismatch; body=%s", w.Code, errorReason(w), w.Body.String())
	}
}

// A runner's walls writes carry the guard, as /me/walls does: a console tab whose signed-in person changed
// is refused before the handler reads the body or the runner.
func TestExpectedPrincipalGuardCoversRunnerWallsWrites(t *testing.T) {
	srv, _, _ := govEscapeFixture(t, &capStore{})
	cfg := srv.cfg
	cfg.OIDC = nil
	cfg.LocalMode = true
	cfg.LocalOperator = "local:test"
	cfg.LocalLoopback = true
	h := panicFails(t, New(cfg).Handler())
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		r := httptest.NewRequest(method, "/api/v1/me/runners/00000000-0000-0000-0000-000000000001/walls", strings.NewReader(`{}`))
		r.Header.Set(expectedPrincipalHeader, url.PathEscape(adminTokenPrincipal))
		r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusPreconditionFailed || errorReason(w) != reasonExpectedPrincipalMismatch {
			t.Errorf("%s under another principal = %d %q, want 412 expected_principal_mismatch; body=%s", method, w.Code, errorReason(w), w.Body.String())
		}
	}
}
