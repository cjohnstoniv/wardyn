// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// replicaWithoutConsoleSignIn is a second replica over l's database, wired as cmd/wardynd wires one with console
// sign-in off: no OIDC and no SessionRevocations, and portalRev (cmd/wardynd's portalRevocationsFor) as the
// issuer portals' cutoff store.
func (l *portalLife) replicaWithoutConsoleSignIn(portalRev func(*Config)) *Server {
	cfg := l.h.srv.cfg
	cfg.OIDC = nil
	cfg.PortalRevocations = cfg.SessionRevocations
	cfg.SessionRevocations = nil
	if portalRev != nil {
		portalRev(&cfg)
	}
	return New(cfg)
}

// exchangeOn is delegationPG.exchange against srv.
func exchangeOn(t *testing.T, srv *Server, id uuid.UUID, cred string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{
		"grant_type":         {grantTypeTokenExchange},
		"subject_token":      {"subject-token"},
		"subject_token_type": {tokenTypeAccessToken},
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth(id.String(), cred)
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	return w
}

// With console sign-in off, a portal person suspended and then reactivated cannot exchange a subject token issued
// before the suspension, which is still within its age: the cutoff the suspension wrote refuses it. A token
// issued after the reactivation is exchanged, and its grant records the revocation sequence.
func TestPortalSuspend_OlderTokenRefusedAfterReactivationWithoutConsoleSignIn_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, _ := l.signIn(t, "u1")
	before := l.ver.subj // issued before the suspension
	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	if w := l.post(t, l.admin, principal, "reactivate", ""); w.Code != http.StatusOK {
		t.Fatalf("reactivate = %d %s", w.Code, w.Body.String())
	}
	if ident := l.ident(t, principal); ident.DeactivatedAt != nil {
		t.Fatalf("control: the person is still deactivated after the reactivation (%v)", ident.DeactivatedAt)
	}
	srv := l.replicaWithoutConsoleSignIn(nil)
	if srv.cfg.PortalRevocations == nil || srv.cfg.SessionRevocations != nil || srv.cfg.OIDC != nil {
		t.Fatal("control: the replica is not wired as one with console sign-in off")
	}

	l.ver.subj = before
	if w := exchangeOn(t, srv, l.d.ID, l.cred); w.Code != http.StatusBadRequest {
		t.Errorf("exchange of the token issued before the suspension = %d %s, want 400", w.Code, w.Body.String())
	}
	if got := l.deniedReasons(); len(got) == 0 || got[len(got)-1] != "session_revoked" {
		t.Errorf("denied exchange reasons = %v, want the last to be session_revoked", got)
	}
	if n := l.count(t, `SELECT count(*) FROM portal_grants WHERE principal = $1`, principal); n != 0 {
		t.Fatalf("portal_grants rows after the refused exchange = %d, want 0", n)
	}

	time.Sleep(50 * time.Millisecond)
	l.ver.subj = l.person("u1", "")
	l.ver.subj.IssuedAt = time.Now()
	if w := exchangeOn(t, srv, l.d.ID, l.cred); w.Code != http.StatusOK {
		t.Fatalf("exchange of a token issued after the reactivation = %d %s, want 200", w.Code, w.Body.String())
	}
	if n := l.count(t, `SELECT count(*) FROM portal_grants WHERE principal = $1 AND rev_seq > 0`, principal); n != 1 {
		t.Errorf("portal_grants rows with a revocation sequence after the fresh exchange = %d, want 1", n)
	}
}

// A replica with no cutoff store at all, neither the console's nor the portals', refuses every portal exchange,
// even of a token issued just now, and mints nothing.
func TestPortalExchange_NoCutoffStoreRefuses_PG(t *testing.T) {
	l := newPortalLife(t)
	srv := l.replicaWithoutConsoleSignIn(func(c *Config) { c.PortalRevocations = nil })
	l.ver.subj = l.person("u1", "")
	l.ver.subj.IssuedAt = time.Now()
	w := exchangeOn(t, srv, l.d.ID, l.cred)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("exchange with no cutoff store = %d %s, want 503", w.Code, w.Body.String())
	}
	if got := l.deniedReasons(); len(got) != 1 || got[0] != reasonPortalUnavailable {
		t.Errorf("denied exchange reasons = %v, want [%s]", got, reasonPortalUnavailable)
	}
	if n := l.count(t, `SELECT count(*) FROM portal_grants WHERE principal = $1`, l.ver.subj.Principal); n != 0 {
		t.Errorf("portal_grants rows after the refused exchange = %d, want 0", n)
	}
	// Control: the same exchange on the fixture's own server, which has a cutoff store, is accepted.
	if got := l.exchange(t, l.d.ID, l.cred, "subject-token").Code; got != http.StatusOK {
		t.Errorf("control: the exchange with a cutoff store = %d, want 200", got)
	}
}

// A grant a replica with a cutoff store minted, presented to one with none, is answered as a failed cutoff
// lookup, never served unchecked.
func TestPortalGrant_ServedOnlyWhereTheCutoffCanBeChecked_PG(t *testing.T) {
	l := newPortalLife(t)
	_, bearer := l.signIn(t, "u1")
	if got := l.meCode(t, bearer); got != http.StatusOK {
		t.Fatalf("control: the bearer on the replica that minted it = %d, want 200", got)
	}
	cfg := l.h.srv.cfg
	cfg.SessionRevocations, cfg.PortalRevocations = nil, nil
	w := do(t, New(cfg), http.MethodGet, "/api/v1/me", bearer, "")
	if w.Code != http.StatusServiceUnavailable || respReason(w) != reasonTokenLookupUnavailable {
		t.Errorf("the bearer on a replica with no cutoff store = %d %s, want 503 %s", w.Code, w.Body.String(), reasonTokenLookupUnavailable)
	}
}
