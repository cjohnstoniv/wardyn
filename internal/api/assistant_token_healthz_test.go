// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A health probe that carries an assistant token gets the anonymous body and writes no authz.denied row, however
// often it probes; the same token on a route outside its allow-list still records its refusal.
func TestAssistantTokenHealthProbeWritesNoDeniedRow(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	before := len(e.denied())
	for range 3 {
		if w := e.as(token, http.MethodGet, "/healthz", ""); w.Code != http.StatusOK {
			t.Fatalf("/healthz with an assistant token = %d %s, want 200", w.Code, w.Body)
		}
	}
	if got := len(e.denied()); got != before {
		t.Errorf("%d authz.denied rows after three probes, want %d", got, before)
	}
	wantReason(t, e.as(token, http.MethodGet, "/api/v1/runs", ""), http.StatusForbidden, "assistant_scope")
	if got := len(e.denied()); got != before+1 {
		t.Errorf("%d authz.denied rows after a refused route, want %d", got, before+1)
	}
}
