// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// With WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY on (GovernanceUnitPutCreates false), PUT updates a
// profile that exists and answers 404 for an id no row holds; off, it still creates.
func TestGovernanceUnitPut_CreatesOnlyWithTheSwitchOff(t *testing.T) {
	existing := types.GovernanceUnit{ID: uuid.New(), Name: "interns"}
	for _, on := range []bool{false, true} {
		st := &govCrudStore{profiles: []types.GovernanceUnit{existing}}
		srv, _ := govCrudServer(t, st)
		srv.cfg.GovernanceUnitPutCreates = !on

		absent := uuid.New()
		w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+absent.String(), adminToken, `{"name":"new","ceiling":{"min_confinement_class":"CC2"}}`)
		switch {
		case on && (w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID || st.lastProfile.ID == absent):
			t.Errorf("switch on: PUT to an absent id = %d %s (stored %s), want 404 %s and no row", w.Code, w.Body.String(), st.lastProfile.ID, reasonGovernanceUnitNotFoundByID)
		case !on && (w.Code != http.StatusOK || st.lastProfile.ID != absent):
			t.Errorf("switch off: PUT to an absent id = %d %s, want 200 and a row at that id", w.Code, w.Body.String())
		}
		if w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+existing.ID.String(), adminToken, `{"name":"interns-2","ceiling":{"min_confinement_class":"CC2"}}`); w.Code != http.StatusOK || st.lastProfile.ID != existing.ID {
			t.Errorf("switch %v: PUT to an existing id = %d %s, want 200", on, w.Code, w.Body.String())
		}
	}
}

// With the switch off, a PUT that creates a profile is logged once the write has stored it, not before: a
// write the store fails created nothing, and an update to an existing id was never a create.
func TestGovernanceUnitPut_CreateIsLoggedOnlyOnceStored(t *testing.T) {
	const logLine = "a PUT created a governance profile"
	existing := types.GovernanceUnit{ID: uuid.New(), Name: "interns"}
	body := `{"name":"new","ceiling":{"min_confinement_class":"CC2"}}`
	run := func(t *testing.T, id uuid.UUID, failStore bool) (int, string) {
		t.Helper()
		st := &govCrudStore{profiles: []types.GovernanceUnit{existing}}
		if failStore {
			st.upsertProfileErr = errors.New("store: down")
		}
		srv, _ := govCrudServer(t, st)
		srv.cfg.GovernanceUnitPutCreates = true // the switch off: only then can a PUT create
		var logged lockedBuffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })
		w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+id.String(), adminToken, body)
		return w.Code, logged.String()
	}

	if code, logged := run(t, uuid.New(), false); code != http.StatusOK || strings.Count(logged, logLine) != 1 {
		t.Errorf("a stored create: code %d, logged %d times, want 200 and once", code, strings.Count(logged, logLine))
	}
	if code, logged := run(t, uuid.New(), true); code == http.StatusOK || strings.Contains(logged, logLine) {
		t.Errorf("a create the store failed: code %d, logged %v, want a failure and no log line", code, strings.Contains(logged, logLine))
	}
	if code, logged := run(t, existing.ID, false); code != http.StatusOK || strings.Contains(logged, logLine) {
		t.Errorf("an update to an existing id: code %d, logged %v, want 200 and no log line", code, strings.Contains(logged, logLine))
	}
}

// WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY unset is on: a server whose Config leaves
// GovernanceUnitPutCreates at its zero value answers a PUT to an absent id 404 and stores nothing.
func TestGovernanceUnitPut_DefaultRefusesCreateAtID(t *testing.T) {
	st := &govCrudStore{}
	srv, _ := govCrudServer(t, st)
	absent := uuid.New()
	w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+absent.String(), adminToken, `{"name":"new","ceiling":{"min_confinement_class":"CC2"}}`)
	if w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID || st.lastProfile.ID == absent {
		t.Errorf("default: PUT to an absent id = %d %s (stored %s), want 404 %s and no row", w.Code, w.Body.String(), st.lastProfile.ID, reasonGovernanceUnitNotFoundByID)
	}
}

// With the switch off, a store with no governance transaction answers whether the id a PUT would create at
// was a deleted profile's: a retired id is the PUT's 404 and nothing is stored, and a store that cannot say
// refuses the create rather than making it unchecked.
func TestGovernanceUnitPut_CreateAtARetiredIDOnAPlainStore(t *testing.T) {
	body := `{"name":"new","ceiling":{"min_confinement_class":"CC2"}}`
	retired := uuid.New()
	st := &govCrudStore{retired: map[uuid.UUID]bool{retired: true}}
	srv, _ := govCrudServer(t, st)
	srv.cfg.GovernanceUnitPutCreates = true
	w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+retired.String(), adminToken, body)
	if w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID || st.lastProfile.ID == retired {
		t.Errorf("PUT at a retired id = %d %s (stored %s), want 404 %s and no row", w.Code, w.Body.String(), st.lastProfile.ID, reasonGovernanceUnitNotFoundByID)
	}
	free := uuid.New()
	if w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+free.String(), adminToken, body); w.Code != http.StatusOK || st.lastProfile.ID != free {
		t.Errorf("PUT at a free id = %d %s, want 200 and a row there", w.Code, w.Body.String())
	}

	blind := &govCrudStore{}
	srv = New(baseTestConfig(newHarness(t), struct{ store.Store }{blind})) // no GovernanceUnitIDNamed: the read cannot be made
	srv.cfg.GovernanceUnitPutCreates = true
	absent := uuid.New()
	if w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+absent.String(), adminToken, body); w.Code != http.StatusInternalServerError || blind.lastProfile.ID == absent {
		t.Errorf("PUT create on a store that cannot read retired ids = %d %s (stored %s), want 500 and no row", w.Code, w.Body.String(), blind.lastProfile.ID)
	}
}
