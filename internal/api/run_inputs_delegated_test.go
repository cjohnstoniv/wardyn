// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

// A portal's delegated token has no door to run inputs: the upload and the delete are off its allow-list, so the
// refusal is the allow-list's, and an id it names gets the same body whether or not the input exists.
func TestRunInputs_DelegatedDoorsRefused(t *testing.T) {
	h := newExchHarness(t)
	d, _ := h.seedPortal(nil)
	tok, _ := h.portalGrantFor(d, oidc.PortalPrincipal(portalTestIssuer, "u1"))
	if delegationAllowed["POST /api/v1/run-inputs"] || delegationAllowed["DELETE /api/v1/run-inputs/{id}"] {
		t.Fatal("a run-input route is on the delegation allow-list")
	}
	for _, door := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/run-inputs?name=a.bin"},
		{http.MethodDelete, "/api/v1/run-inputs/6f1f3a58-0c6f-4c52-9d1a-2b1c0b0e5a11"},
		{http.MethodDelete, "/api/v1/run-inputs/00000000-0000-0000-0000-000000000000"},
	} {
		w := do(t, h.srv, door.method, door.path, tok, "x")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "delegation_scope") {
			t.Errorf("%s %s = %d %s, want 403 delegation_scope", door.method, door.path, w.Code, w.Body)
		}
	}
}
