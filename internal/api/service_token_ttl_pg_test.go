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

// TestServiceIdentity_MintUnderServiceTokenMaxTTL: with WARDYN_SERVICE_TOKEN_MAX_TTL set above the personal cap,
// both kinds the sponsor mints at the identity's door take it, an omitted lifetime gets it, a longer one is cut
// to it, and the service_identity.token.create row records the cut. The token's own GET /me reads the expiry.
func TestServiceIdentity_MintUnderServiceTokenMaxTTL(t *testing.T) {
	const day = 24 * time.Hour
	e := newSvcEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	e.h.srv.cfg.APITokenMaxTTL = 30 * day
	e.h.srv.cfg.ServiceTokenMaxTTL = 60 * day
	for _, c := range []struct {
		body    string
		clamped float64 // ttl_clamped_from_seconds, 0 = absent
	}{
		{`{"name":"ci"}`, 0},
		{`{"name":"ci","ttl_seconds":999999999}`, 999999999},
		{`{"name":"ci","kind":"inbound","ttl_seconds":999999999}`, 999999999},
	} {
		w := e.mintReq(t, e.sponsor, svcName, c.body)
		var tok types.APIToken
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &tok) != nil || tok.ExpiresAt == nil {
			t.Fatalf("mint %s: %d %s, want 201 with an expiry", c.body, w.Code, w.Body.String())
		}
		if got := tok.ExpiresAt.Sub(tok.CreatedAt); got != 60*day {
			t.Errorf("mint %s: lifetime %s, want the service cap, 60 days", c.body, got)
		}
		rows := e.auditRows("service_identity.token.create")
		if len(rows) == 0 {
			t.Fatalf("mint %s: no service_identity.token.create row", c.body)
		}
		var data map[string]any
		if err := json.Unmarshal(rows[len(rows)-1].Data, &data); err != nil {
			t.Fatal(err)
		}
		if got, _ := data["ttl_clamped_from_seconds"].(float64); got != c.clamped {
			t.Errorf("mint %s: ttl_clamped_from_seconds = %v, want %v", c.body, data["ttl_clamped_from_seconds"], c.clamped)
		}
		if tok.Inbound { // an inbound token authenticates nothing on the API
			continue
		}
		var me struct {
			Service *meServiceReach `json:"service"`
		}
		if r := e.as(t, tok.Token, http.MethodGet, "/api/v1/me", ""); r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &me) != nil ||
			me.Service == nil || me.Service.TokenExpiresAt == nil || !me.Service.TokenExpiresAt.Equal(*tok.ExpiresAt) {
			t.Errorf("mint %s: GET /me = %d %s, want a service block whose token_expires_at is %v", c.body, r.Code, r.Body.String(), tok.ExpiresAt)
		}
	}
}
