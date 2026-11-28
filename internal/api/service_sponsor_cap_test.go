// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// The sponsor cap's pins that need no database: the wire form of its two refusals, the guard on turning it on,
// and the shape of the context the sponsor's own request is resolved in.

func TestWriteServerError_SponsorUnresolvedIs403(t *testing.T) {
	err := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", &errServiceSponsorUnresolved{sponsor: "s", cause: sponsorCauseNoSignIn}))
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
	w := httptest.NewRecorder()
	writeServerError(w, r, "resolve", err)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	if got := errorReason(w); got != "service_sponsor_unresolved" {
		t.Errorf("reason = %q, want the literal service_sponsor_unresolved", got)
	}
	if !strings.Contains(w.Body.String(), serviceSponsorUnresolvedMsg) {
		t.Errorf("body %s lacks the message", w.Body.String())
	}
}

func TestWriteServerError_SponsorCapConflictIs409(t *testing.T) {
	err := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", &errServiceSponsorCapConflict{sponsor: "s", field: "limits"}))
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
	w := httptest.NewRecorder()
	writeServerError(w, r, "resolve", err)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
	if got := errorReason(w); got != "service_sponsor_cap_conflict" {
		t.Errorf("reason = %q, want the literal service_sponsor_cap_conflict", got)
	}
}

func TestCeilingErrorStatus_SponsorCapErrors(t *testing.T) {
	if got := ceilingErrorStatus(fmt.Errorf("x: %w", &errServiceSponsorUnresolved{})); got != http.StatusForbidden {
		t.Errorf("unresolved = %d, want 403", got)
	}
	if got := ceilingErrorStatus(fmt.Errorf("x: %w", &errServiceSponsorCapConflict{})); got != http.StatusConflict {
		t.Errorf("conflict = %d, want 409", got)
	}
}

// sponsor_cap needs single sign-on to read the sponsor's sign-in: with none, turning it on is a 409 needs_sso,
// on create and on PATCH, and before the four-eyes hold; turning it off is accepted.
func TestServiceIdentitySponsorCapNeedsSSO(t *testing.T) {
	t.Setenv(envGovernanceSecondHuman, "1")
	st := newSvcEndStore(svcEndOpsBot())
	e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil; c.OIDC = nil })
	patch := func(body string) *httptest.ResponseRecorder {
		return svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", body)
	}
	if w := patch(`{"sponsor_cap":true}`); w.Code != http.StatusConflict || errorReason(w) != "needs_sso" {
		t.Errorf("PATCH sponsor_cap true = %d %s, want 409 needs_sso", w.Code, w.Body.String())
	}
	if w := patch(`{"sponsor_cap":false}`); w.Code == http.StatusConflict {
		t.Errorf("PATCH sponsor_cap false = %d %s, want it accepted without single sign-on", w.Code, w.Body.String())
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/service-identities", strings.NewReader(`{"name":"new-bot","sponsor":"sub-pat","sponsor_cap":true}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.srv.handleCreateServiceIdentity(w, r.WithContext(withOIDCHuman(r.Context(), "sub-secadmin")))
	if w.Code != http.StatusConflict || errorReason(w) != "needs_sso" {
		t.Errorf("create with sponsor_cap = %d %s, want 409 needs_sso", w.Code, w.Body.String())
	}
}

// The context the sponsor's request is resolved in carries no service marker (else the service skip in the
// user-type restrictions would skip the sponsor's other matched types), none of the request's memos, and
// silences audit rows; it ends with the caller's.
func TestSponsorContextCarriesNoServiceMarker(t *testing.T) {
	base := withServiceIdentity(withOIDCHuman(context.Background(), "service:ops-bot"), "ops-bot", "sub-pat")
	if _, _, ok := serviceIdentityFromContext(base); !ok {
		t.Fatal("setup: the service marker is missing from the request context")
	}
	caller, cancel := context.WithCancel(base)
	sctx, stop := sponsorContext(caller, sponsorIdentity{sub: "sub-pat", email: "pat@corp.example", role: "user",
		userType: types.UserTypeStandard, groups: []string{"g"}}, contextChoice{})
	defer stop()
	if _, _, ok := serviceIdentityFromContext(sctx); ok {
		t.Error("the sponsor's context carries the service marker")
	}
	if got := oidcHumanFromContext(sctx); got != "sub-pat" {
		t.Errorf("human on the sponsor's context = %q, want the sponsor", got)
	}
	if !isDisplayRead(sctx) {
		t.Error("the sponsor's context is not a silenced read")
	}
	if sctx.Err() != nil {
		t.Fatalf("sponsor context ended before its caller: %v", sctx.Err())
	}
	cancel()
	<-sctx.Done()
}

func TestServiceUpdateHeld(t *testing.T) {
	yes, no := true, false
	s := "sponsor"
	for _, tc := range []struct {
		name string
		req  updateServiceIdentityRequest
		want bool
	}{
		{"empty", updateServiceIdentityRequest{}, false},
		{"sponsor", updateServiceIdentityRequest{Sponsor: &s}, true},
		{"cap_off", updateServiceIdentityRequest{SponsorCap: &no}, true},
		{"cap_on", updateServiceIdentityRequest{SponsorCap: &yes}, false},
		{"suspend", updateServiceIdentityRequest{Suspended: &yes}, false},
		{"sponsor_and_cap_on", updateServiceIdentityRequest{Sponsor: &s, SponsorCap: &yes}, true},
	} {
		if got := serviceUpdateHeld(tc.req); got != tc.want {
			t.Errorf("%s: held = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServiceIdentityChangeOfCopiesSponsorCap(t *testing.T) {
	on := true
	ch := serviceIdentityChangeOf(client.UpdateServiceIdentityRequest{SponsorCap: &on}, "sec")
	if ch.SponsorCap == nil || !*ch.SponsorCap || ch.By != "sec" {
		t.Errorf("change = %+v, want sponsor_cap true by sec", ch)
	}
}

// The base a held change is reviewed against is hashed from its JSON: an uncapped identity's carries no
// sponsor_cap key, so a change held before the column existed still matches.
func TestServiceIdentityBaseOmitsSponsorCapWhenOff(t *testing.T) {
	b, err := json.Marshal(serviceIdentityBaseOf(types.ServiceIdentity{Name: "n", Sponsor: "s"}))
	if err != nil || strings.Contains(string(b), "sponsor_cap") {
		t.Errorf("uncapped base %s (%v) names sponsor_cap", b, err)
	}
	b, err = json.Marshal(serviceIdentityBaseOf(types.ServiceIdentity{Name: "n", Sponsor: "s", SponsorCap: true}))
	if err != nil || !strings.Contains(string(b), `"sponsor_cap":true`) {
		t.Errorf("capped base %s (%v) lacks sponsor_cap", b, err)
	}
}

func TestServiceIdentityDiffViewShowsSponsorCap(t *testing.T) {
	b, err := json.Marshal(serviceIdentityViewOf(types.ServiceIdentity{Name: "n", Sponsor: "s"}))
	if err != nil || !strings.Contains(string(b), `"sponsor_cap":false`) {
		t.Errorf("diff view %s (%v), want sponsor_cap shown even when off", b, err)
	}
}
