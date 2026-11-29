// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// One live-session rule for a CLI computer: its idle end is its end for approving and redeeming an
// admin step-up, for the lifetime of every token it mints, for every acceptance of its bearers, for
// the Mac window bound to it, and for its row in Signed-in CLIs.
//
// Guarded by WARDYN_TEST_PG (throwawayBarePGPool): skipped cleanly when unset, must PASS when set.

func idleHourEnv(t *testing.T) *cliEnv {
	t.Helper()
	return newCLIEnv(t, func(c *Config) { c.CLISignIn.SessionIdle = time.Hour })
}

func TestPG_CLISession_IdleEndRefusesTheStepUpApproval(t *testing.T) {
	e := idleHourEnv(t)
	c, g := e.signIn(e.super, nil)
	e.advance(61 * time.Minute)
	si := c.create(func(r *types.CLISignInCreateRequest) { r.Admin, r.SessionID = true, &g.SessionID })
	wantCLIReason(t, e.approve(e.super, si.ID), http.StatusConflict, reasonCLIAdminNeedsSession)
}

// The code of a loopback approval lives 60 seconds, so the step-up is approved 30 seconds before the
// idle end and redeemed 15 seconds after it.
func TestPG_CLISession_IdleEndRefusesTheStepUpRedemption(t *testing.T) {
	e := idleHourEnv(t)
	c, g := e.signIn(e.super, nil)
	e.advance(59*time.Minute + 30*time.Second)
	si := c.create(func(r *types.CLISignInCreateRequest) { r.Admin, r.SessionID = true, &g.SessionID })
	w := e.approve(e.super, si.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("approve inside the idle lifetime = %d %s", w.Code, w.Body)
	}
	ap := decodeJSON[types.CLISignInApproveResponse](t, w)
	e.advance(45 * time.Second)
	wantCLIReason(t, c.token(si.ID, ap.Code), http.StatusUnauthorized, reasonCLISignInInvalid)
}

func TestPG_CLISession_TokensEndByTheIdleEnd(t *testing.T) {
	e := newCLIEnv(t, func(c *Config) { c.CLISignIn.SessionIdle = 30 * time.Minute })
	// An admin's own computer: a step-up is approved only on a live session of the approver (cliAdminSessionOK).
	c, g := e.signIn(e.super, nil)
	if !g.AccessExpiresAt.Equal(g.IdleExpiresAt) {
		t.Fatalf("first grant = access ends %s, idle ends %s, want the same instant", g.AccessExpiresAt, g.IdleExpiresAt)
	}
	e.advance(20 * time.Minute)
	w := c.refresh(g.SessionID, g.Secret)
	if w.Code != http.StatusOK {
		t.Fatalf("refresh = %d %s", w.Code, w.Body)
	}
	g2 := decodeJSON[types.CLISessionGrant](t, w)
	if !g2.AccessExpiresAt.Equal(g2.IdleExpiresAt) {
		t.Fatalf("refresh grant = access ends %s, idle ends %s, want the same instant", g2.AccessExpiresAt, g2.IdleExpiresAt)
	}
	admin := c.stepUp(e.super, g2.SessionID)
	if admin.AccessExpiresAt.After(g2.IdleExpiresAt) {
		t.Fatalf("a step-up minted then ends %s, after the session's idle end %s", admin.AccessExpiresAt, g2.IdleExpiresAt)
	}
}

func TestPG_CLISession_IdleComputerIsListedAndSignsOut(t *testing.T) {
	e := idleHourEnv(t)
	_, g := e.signIn(e.user, nil)
	e.advance(61 * time.Minute)
	list := decodeJSON[[]types.CLISession](t, e.req(http.MethodGet, "/api/v1/me/cli-sessions", "", e.user, "", "", ""))
	if len(list) != 1 || list[0].ID != g.SessionID || !list[0].IdleExpiresAt.Before(e.clock) {
		t.Fatalf("Signed-in CLIs after the idle end = %+v, want the computer listed with an idle end in the past", list)
	}
	if w := e.req(http.MethodDelete, "/api/v1/me/cli-sessions/"+g.SessionID.String(), "", e.user, "", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("Sign out of an idle computer = %d %s, want 204", w.Code, w.Body)
	}
	list = decodeJSON[[]types.CLISession](t, e.req(http.MethodGet, "/api/v1/me/cli-sessions", "", e.user, "", "", ""))
	if len(list) != 0 {
		t.Fatalf("Signed-in CLIs after Sign out = %+v, want none", list)
	}
}

// A token whose stored expiry lies past its session's idle end (minted before the upgrade, or before the
// idle setting was shortened) is refused by the session rule alone: this test moves the daemon's clock,
// not Postgres's now(), so the SQL expiry never fires here.
func TestPG_CLISession_AdminTokenSpanningTheIdleEndIsRefused(t *testing.T) {
	e := idleHourEnv(t)
	c, g := e.signIn(e.super, nil)
	c2, g2 := e.signIn(e.super, nil)
	e.advance(50 * time.Minute)
	w := c2.refresh(g2.SessionID, g2.Secret)
	if w.Code != http.StatusOK {
		t.Fatalf("control refresh = %d %s", w.Code, w.Body)
	}
	g2 = decodeJSON[types.CLISessionGrant](t, w)
	admin := c.stepUp(e.super, g.SessionID)
	if code, role := e.me(admin.AccessToken); code != http.StatusOK || role != oidc.RoleAdmin {
		t.Fatalf("the step-up token inside the idle lifetime = %d %q, want 200 admin", code, role)
	}
	e.advance(11 * time.Minute)
	if code, _ := e.me(admin.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("the cli_admin token after the idle end = %d, want 401", code)
	}
	if code, _ := e.me(g.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("the cli_access token after the idle end = %d, want 401", code)
	}
	if code, _ := e.me(g2.AccessToken); code != http.StatusOK {
		t.Fatalf("the control session's token, refreshed at 50 minutes = %d, want 200", code)
	}
	path := "/api/v1/me/cli-sessions/" + g.SessionID.String()
	if w := e.req(http.MethodDelete, path, admin.AccessToken, nil, "", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("wardyn logout with the idle computer's admin bearer = %d %s, want 401", w.Code, w.Body)
	}
	if w := e.req(http.MethodDelete, path, "", e.super, "", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("the person's Sign out of the idle row = %d %s, want 204", w.Code, w.Body)
	}
	if n := liveSessionTokens(t, e, g.SessionID); n != 0 {
		t.Fatalf("live access tokens of the signed-out session = %d, want 0", n)
	}
	if code, _ := e.me(admin.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("the cli_admin token after Sign out = %d, want 401", code)
	}
}

func TestPG_MacWindow_IdleCLISessionClosesTheWindow(t *testing.T) {
	e := idleHourEnv(t)
	_, g := e.signIn(e.user, nil)
	ctx := context.Background()
	e.advance(59 * time.Minute)
	if gone, err := e.srv.macWindowCredentialGone(ctx, macWindowAuthority{CLISessionID: g.SessionID}); err != nil || gone {
		t.Fatalf("window of a computer 59 minutes into its idle hour = gone %v, err %v, want kept", gone, err)
	}
	e.advance(2 * time.Minute)
	if gone, err := e.srv.macWindowCredentialGone(ctx, macWindowAuthority{CLISessionID: g.SessionID}); err != nil || !gone {
		t.Fatalf("window of a computer past its idle end = gone %v, err %v, want closed", gone, err)
	}
}
