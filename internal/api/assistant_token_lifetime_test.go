// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestAssistantTokenMint_TTLAgainstCap pins an assistant token's lifetime: it always expires, 7 days when none
// is asked for, at most 30 days and never past the deployment's cap; a lifetime that is too long is cut to the
// limit and the cut is on the audit row, and a negative one is a 400.
func TestAssistantTokenMint_TTLAgainstCap(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name        string
		maxTTL      time.Duration
		ttl         string // the ttl_seconds member of the body, "" for none
		wantLife    time.Duration
		wantClamped int64 // ttl_clamped_from_seconds, 0 = absent
	}{
		{"omitted, no cap", 0, "", 7 * day, 0},
		{"zero, no cap", 0, `,"ttl_seconds":0`, 7 * day, 0},
		{"2 days, no cap", 0, `,"ttl_seconds":172800`, 2 * day, 0},
		{"30 days, no cap", 0, `,"ttl_seconds":2592000`, 30 * day, 0},
		{"31 days, no cap", 0, `,"ttl_seconds":2678400`, 30 * day, 2678400},
		{"omitted, 1 day cap", day, "", day, 0},
		{"zero, 1 day cap", day, `,"ttl_seconds":0`, day, 0},
		{"12 hours, 1 day cap", day, `,"ttl_seconds":43200`, 12 * time.Hour, 0},
		{"7 days, 1 day cap", day, `,"ttl_seconds":604800`, day, 604800},
		{"31 days, 1 day cap", day, `,"ttl_seconds":2678400`, day, 2678400},
		{"omitted, 60 day cap", 60 * day, "", 7 * day, 0},
		{"31 days, 60 day cap", 60 * day, `,"ttl_seconds":2678400`, 30 * day, 2678400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssistantTokenEnv(t)
			e.srv.cfg.APITokenMaxTTL = tc.maxTTL
			_, cookie := e.person()
			w := doSSO(t, e.srv, http.MethodPost, "/api/v1/me/tokens", cookie, `{"name":"agent","kind":"assistant"`+tc.ttl+`}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("mint: code = %d, want 201; body=%s", w.Code, w.Body)
			}
			var created types.APIToken
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			if created.ExpiresAt == nil {
				t.Fatalf("expires_at = nil, want created_at + %s", tc.wantLife)
			}
			if got := created.ExpiresAt.Sub(created.CreatedAt); got != tc.wantLife {
				t.Errorf("lifetime = %s, want %s", got, tc.wantLife)
			}
			var data map[string]any
			if err := json.Unmarshal(lastAuditEvent(t, e.h.audit.snapshot(), "token.create").Data, &data); err != nil {
				t.Fatal(err)
			}
			got, clamped := data["ttl_clamped_from_seconds"].(float64)
			if int64(got) != tc.wantClamped || clamped != (tc.wantClamped != 0) {
				t.Errorf("token.create ttl_clamped_from_seconds = %v (present %v), want %d", data["ttl_clamped_from_seconds"], clamped, tc.wantClamped)
			}
			if data["kind"] != types.APITokenKindAssistant {
				t.Errorf("token.create kind = %v, want assistant", data["kind"])
			}
		})
	}
}

// A negative TTL is a 400 before anything is minted or audited, whatever the cap says.
func TestAssistantTokenMint_NegativeTTLIsRefused(t *testing.T) {
	for _, maxTTL := range []time.Duration{0, time.Hour} {
		e := newAssistantTokenEnv(t)
		e.srv.cfg.APITokenMaxTTL = maxTTL
		_, cookie := e.person()
		w := doSSO(t, e.srv, http.MethodPost, "/api/v1/me/tokens", cookie, `{"name":"agent","kind":"assistant","ttl_seconds":-1}`)
		wantReason(t, w, http.StatusBadRequest, reasonAPITokenTTLInvalid)
		if n := countAction(e.h.audit, "token.create"); n != 0 {
			t.Errorf("cap %s: %d token.create rows after a refused mint, want 0", maxTTL, n)
		}
	}
}
