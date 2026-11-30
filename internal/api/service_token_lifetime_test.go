// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestServiceTokenLifetime pins the lifetime of a token minted at a service identity's door against
// WARDYN_SERVICE_TOKEN_MAX_TTL and WARDYN_API_TOKEN_MAX_TTL (the personal cap, 30 days here). Unset, it is
// today's rule: 90 days, or the personal cap when that is lower. Set, it alone caps the token, below, at or
// above the personal cap, and never past 90 days. A person's inbound token keeps today's rule whatever it says.
func TestServiceTokenLifetime(t *testing.T) {
	const day = 24 * time.Hour
	const personal = 30 * day
	year := int64(365 * day / time.Second)
	for _, tc := range []struct {
		name             string
		personal, svcMax time.Duration
		wantLimit        time.Duration
	}{
		{"unset, no personal cap", 0, 0, 90 * day},
		{"unset, personal cap", personal, 0, personal},
		{"below the personal cap", personal, 7 * day, 7 * day},
		{"at the personal cap", personal, personal, personal},
		{"above the personal cap", personal, 60 * day, 60 * day},
		{"90 days", personal, 90 * day, 90 * day},
		{"above 90 days, which boot refuses", personal, 100 * day, 90 * day},
		{"set, no personal cap", 0, 60 * day, 60 * day},
		{"negative, which boot refuses", personal, -day, personal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{APITokenMaxTTL: tc.personal, ServiceTokenMaxTTL: tc.svcMax}}
			for _, c := range []struct {
				requested         int64
				wantLife, clamped time.Duration
			}{
				{0, tc.wantLimit, 0},
				{3600, time.Hour, 0},
				{int64(tc.wantLimit / time.Second), tc.wantLimit, 0},
				{year, tc.wantLimit, 365 * day},
			} {
				life, clampedFrom, ok := s.serviceTokenLifetime(httptest.NewRecorder(), c.requested)
				if !ok || life != c.wantLife || clampedFrom != c.clamped {
					t.Errorf("serviceTokenLifetime(%d) = %s, %s, %v; want %s, %s, true", c.requested, life, clampedFrom, ok, c.wantLife, c.clamped)
				}
			}
			// A person's inbound token: 90 days, or the personal cap when lower, never the service cap.
			wantPersonal := 90 * day
			if tc.personal > 0 {
				wantPersonal = tc.personal
			}
			if life, clampedFrom, ok := s.inboundTokenLifetime(httptest.NewRecorder(), year); !ok || life != wantPersonal || clampedFrom != 365*day {
				t.Errorf("inboundTokenLifetime(a year) = %s, %s, %v; want %s, %s, true", life, clampedFrom, ok, wantPersonal, 365*day)
			}
			for _, bad := range []int64{-1, apiTokenMaxTTLSeconds + 1} {
				w := httptest.NewRecorder()
				if _, _, ok := s.serviceTokenLifetime(w, bad); ok || w.Code != http.StatusBadRequest {
					t.Errorf("serviceTokenLifetime(%d) = ok %v, %d; want a 400", bad, ok, w.Code)
				}
			}
		})
	}
}

// TestServiceTokenLifetime_ClampIsAudited: a clamp the service cap makes is on the mint's row, as
// ttl_clamped_from_seconds, the lifetime that was asked for.
func TestServiceTokenLifetime_ClampIsAudited(t *testing.T) {
	s := &Server{cfg: Config{APITokenMaxTTL: time.Hour, ServiceTokenMaxTTL: 2 * time.Hour}}
	life, clampedFrom, ok := s.serviceTokenLifetime(httptest.NewRecorder(), 3*3600)
	if !ok || life != 2*time.Hour || clampedFrom != 3*time.Hour {
		t.Fatalf("serviceTokenLifetime(3h) = %s, %s, %v; want 2h, 3h, true", life, clampedFrom, ok)
	}
	exp := time.Now().Add(life)
	detail := mintAuditDetail(types.APIToken{Name: "ci", ExpiresAt: &exp}, clampedFrom, nil)
	if got := detail["ttl_clamped_from_seconds"]; got != int64(3*3600) {
		t.Errorf("mint row ttl_clamped_from_seconds = %v, want %d", got, 3*3600)
	}
}

// TestInboundTokenMint_ServiceCapDoesNotApply: a person's inbound token minted at POST /me/tokens keeps the
// personal cap with WARDYN_SERVICE_TOKEN_MAX_TTL set above it, and the token.create row records the clamp.
func TestInboundTokenMint_ServiceCapDoesNotApply(t *testing.T) {
	srv, _, h := expiryTestServer(t, time.Hour)
	srv.cfg.ServiceTokenMaxTTL = 48 * time.Hour
	w := mintBody(t, srv, `{"name":"ci","kind":"inbound","ttl_seconds":7200}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("mint: code = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	var created types.APIToken
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ExpiresAt == nil || created.ExpiresAt.Sub(created.CreatedAt) != time.Hour {
		t.Fatalf("expires_at = %v, created_at = %v; want an hour, the personal cap", created.ExpiresAt, created.CreatedAt)
	}
	var data map[string]any
	if err := json.Unmarshal(lastAuditEvent(t, h.audit.snapshot(), "token.create").Data, &data); err != nil {
		t.Fatal(err)
	}
	if got, _ := data["ttl_clamped_from_seconds"].(float64); got != 7200 {
		t.Errorf("token.create ttl_clamped_from_seconds = %v, want 7200", data["ttl_clamped_from_seconds"])
	}
}
