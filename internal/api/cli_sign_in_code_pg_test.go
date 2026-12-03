// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// WARDYN_CLI_SIGN_IN_REQUIRE_CODE: approving a CLI sign-in needs the code the terminal shows, typed on the
// approve page, which then does not show it. On by default since 0.11.0.
//
// Guarded by WARDYN_TEST_PG (throwawayBarePGPool): skipped cleanly when unset, must PASS when set.

func (e *cliEnv) approveWith(id uuid.UUID, body string) *httptest.ResponseRecorder {
	return e.req(http.MethodPost, "/api/v1/me/cli-sign-ins/"+id.String()+"/approve", "", e.user, "", "", body)
}

func (e *cliEnv) signInView(id uuid.UUID) types.CLISignInView {
	e.t.Helper()
	w := e.req(http.MethodGet, "/api/v1/me/cli-sign-ins/"+id.String(), "", e.user, "", "", "")
	if w.Code != http.StatusOK {
		e.t.Fatalf("approve page = %d %s, want 200", w.Code, w.Body)
	}
	return decodeJSON[types.CLISignInView](e.t, w)
}

func TestPG_CLISignIn_RequireCodeRefusesAMissingOrWrongCode(t *testing.T) {
	e := newCLIEnv(t, func(c *Config) { c.CLISignIn.RequireCode = true })
	c := e.client()
	si := c.create(nil)
	wantCLIReason(t, e.approveWith(si.ID, ""), http.StatusBadRequest, reasonCLISignInInvalidRequest)
	wantCLIReason(t, e.approveWith(si.ID, `{"user_code":"WRONG-CODE"}`), http.StatusBadRequest, reasonCLISignInInvalidRequest)
	e.signInView(si.ID) // still pending

	typed := strings.ToLower(strings.ReplaceAll(si.UserCode, "-", ""))
	w := e.approveWith(si.ID, `{"user_code":"`+typed+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("approve with the typed code = %d %s, want 200", w.Code, w.Body)
	}
	ap := decodeJSON[types.CLISignInApproveResponse](t, w)
	if w := c.token(si.ID, ap.Code); w.Code != http.StatusCreated {
		t.Fatalf("token after the typed-code approval = %d %s, want 201", w.Code, w.Body)
	}
}

func TestPG_CLISignIn_RequireCodeHidesTheCodeFromTheApprovePage(t *testing.T) {
	on := newCLIEnv(t, func(c *Config) { c.CLISignIn.RequireCode = true })
	si := on.client().create(nil)
	if got := on.signInView(si.ID).UserCode; got != "" {
		t.Fatalf("approve page with the code check on shows user_code %q, want it empty", got)
	}
	off := newCLIEnv(t)
	si = off.client().create(nil)
	if got := off.signInView(si.ID).UserCode; got != si.UserCode {
		t.Fatalf("approve page with the code check off shows user_code %q, want %q", got, si.UserCode)
	}
}

func TestPG_CLISignIn_CodeCheckOffIgnoresTheBody(t *testing.T) {
	e := newCLIEnv(t)
	si := e.client().create(nil)
	if w := e.approveWith(si.ID, `{"user_code":"WRONG-CODE"}`); w.Code != http.StatusOK {
		t.Fatalf("approve with a wrong code while the check is off = %d %s, want 200", w.Code, w.Body)
	}
}
