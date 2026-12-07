// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// LatestOrganisationAuditEvent is the sensor beat read /healthz makes (latestSensorBeat), which the assistant fake's
// embedded store does not answer: no beat is on record.
func (*assistantTokenStore) LatestOrganisationAuditEvent(context.Context, string, types.ActorType, string) (types.AuditEvent, error) {
	return types.AuditEvent{}, store.ErrNotFound
}

// A health probe that carries an assistant token gets the anonymous body and writes no authz.denied row, however
// often it probes; the same token on a route outside its allow-list still records its refusal.
func TestAssistantTokenHealthProbeWritesNoDeniedRow(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	keysOf := func(token string) []string {
		w := e.as(token, http.MethodGet, "/healthz", "")
		var body map[string]json.RawMessage
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("/healthz = %d %s, want 200 with a JSON body", w.Code, w.Body)
		}
		return slices.Sorted(maps.Keys(body))
	}
	anonymous := keysOf("")
	before := len(e.denied())
	for range 3 {
		got := keysOf(token)
		// The probe is anonymous: the signed-in caller's topology (the runtime behind each class, the component
		// behind each seam) is withheld, and the body is the anonymous one.
		if slices.Contains(got, "components") || slices.Contains(got, "confinement_substrates") || !slices.Equal(got, anonymous) {
			t.Errorf("/healthz keys with an assistant token = %v, want the anonymous body's %v", got, anonymous)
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
