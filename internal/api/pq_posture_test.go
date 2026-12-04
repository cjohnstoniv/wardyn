// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/pqposture"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const postQuantumPosturePath = "/api/v1/post-quantum/posture"

// TestPostQuantumPosture_SecurityTierReadsEveryLink: a member and a caller with no session are refused; the
// security tier reads all nine links in order, the egress policy as stored, and unknown for the API's own
// group because the test connection has no TLS.
func TestPostQuantumPosture_SecurityTierReadsEveryLink(t *testing.T) {
	srv, _, _ := egressBaselineServer(t, types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{PostQuantum: "require"}}})
	if w := doSSO(t, srv, http.MethodGet, postQuantumPosturePath, ssoSession(t, "sub-m", "m@corp.example", oidc.RoleUser), ""); w.Code != http.StatusForbidden {
		t.Errorf("member = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	if w := doSSO(t, srv, http.MethodGet, postQuantumPosturePath, nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no session = %d, want 401", w.Code)
	}
	w := doSSO(t, srv, http.MethodGet, postQuantumPosturePath, ssoSession(t, "sub-s", "s@corp.example", oidc.RoleSecurityAdmin), "")
	if w.Code != http.StatusOK {
		t.Fatalf("security admin = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got pqposture.Posture
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var ids []string
	byID := map[string]pqposture.Link{}
	for _, l := range got.Links {
		ids = append(ids, l.ID)
		byID[l.ID] = l
	}
	if want := "wardyn-peers egress-agent-leg egress-origin-leg egress-opaque-connect public-api ingress-backend-hop ssh-gateway audit-checkpoints azure-kek-wrap"; strings.Join(ids, " ") != want {
		t.Errorf("link ids = %v, want %s", ids, want)
	}
	if !strings.Contains(byID["egress-origin-leg"].Configured, "require hybrid") || !strings.Contains(byID["egress-opaque-connect"].Configured, "refused") {
		t.Errorf("egress require not reflected: origin %q, opaque %q", byID["egress-origin-leg"].Configured, byID["egress-opaque-connect"].Configured)
	}
	if !byID["ssh-gateway"].Disabled {
		t.Errorf("the test server runs no SSH gateway, so the row must say disabled: %+v", byID["ssh-gateway"])
	}
	if len(got.Observed) != 1 || got.Observed[0].Link != "public-api" || got.Observed[0].Group != pqposture.ObservedUnknown {
		t.Errorf("observed = %+v, want unknown for a connection without TLS", got.Observed)
	}
}

// A request that carries forwarding headers is an ingress's hop: the public row stays unknown.
func TestPostQuantumPosture_ForwardedRequestIsNotThePublicLeg(t *testing.T) {
	srv, _, _ := egressBaselineServer(t, types.SiteConfig{})
	req := httptest.NewRequest(http.MethodGet, postQuantumPosturePath, nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.AddCookie(ssoSession(t, "sub-s", "s@corp.example", oidc.RoleSecurityAdmin))
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, req)
	var got pqposture.Posture
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	if len(got.Observed) != 1 || got.Observed[0].Link != "ingress-backend-hop" || got.Observed[0].Group != pqposture.ObservedUnknown {
		t.Errorf("observed = %+v, want the hop row, unknown (no TLS in the test)", got.Observed)
	}
}
