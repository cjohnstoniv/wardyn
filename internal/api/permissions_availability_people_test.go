// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// availabilityPeopleStore is capStore with the people an OIDC deployment keeps.
type availabilityPeopleStore struct {
	*capStore
	people []types.Person
}

func (s *availabilityPeopleStore) ListPeople(context.Context) ([]types.Person, error) {
	return s.people, nil
}
func (s *availabilityPeopleStore) GetPerson(context.Context, string) (types.Person, error) {
	return types.Person{}, store.ErrNotFound
}
func (s *availabilityPeopleStore) CreatePerson(_ context.Context, p types.Person) (types.Person, bool, error) {
	return p, false, nil
}
func (s *availabilityPeopleStore) MarkPersonSignedIn(context.Context, string, time.Time) error {
	return nil
}

var _ store.PersonStore = (*availabilityPeopleStore)(nil)

var availabilityPeople = []types.Person{
	{Principal: "00u1a2b3c4", Email: "dana@example.com"},
	{Principal: "00u9z8y7x6", Email: "lee@example.com"},
	{Principal: "00u5shared", Email: "team@example.com"},
	{Principal: "00u6shared", Email: "team@example.com"},
}

// A user row is checked as capabilitySubjects matches it: a principal (in any case) is fine; a name off the People
// page is no one; an email is fine only when sign-in vouches for email, and otherwise names its one owner.
func TestAvailabilityWarnings_UserRowsAgainstPeople(t *testing.T) {
	byPrincipal := grant(types.CapabilitySubjectUser, "00U1A2B3C4", capModelProvider, "corp", types.CapabilityAllow)
	byName := grant(types.CapabilitySubjectUser, "dana", capModelProvider, "corp", types.CapabilityAllow)
	byEmail := grant(types.CapabilitySubjectUser, "lee@example.com", capModelProvider, "corp", types.CapabilityAllow)
	shared := grant(types.CapabilitySubjectUser, "team@example.com", capModelProvider, "corp", types.CapabilityAllow)
	service := grant(types.CapabilitySubjectUser, types.ServicePrincipalPrefix+"ci", capModelProvider, "corp", types.CapabilityAllow)
	typ := grant(types.CapabilitySubjectUserType, "developer", capModelProvider, "corp", types.CapabilityAllow)
	allowed := []types.CapabilityGrant{byPrincipal, byName, byEmail, shared, service, typ}

	got := userGrantWarnings(allowed, availabilityPeople, false)
	want := []availabilityWarning{
		{GrantID: byName.ID, Subject: "dana", Kind: availabilityWarnUnknown},
		{GrantID: byEmail.ID, Subject: "lee@example.com", Kind: availabilityWarnUnverifiedEmail, Principal: "00u9z8y7x6"},
		{GrantID: shared.ID, Subject: "team@example.com", Kind: availabilityWarnUnverifiedEmail},
	}
	if len(got) != len(want) {
		t.Fatalf("warnings = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("warning %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	trusted := userGrantWarnings(allowed, availabilityPeople, true)
	if len(trusted) != 1 || trusted[0].GrantID != byName.ID {
		t.Fatalf("with email trusted, warnings = %+v; want only the user-name row", trusted)
	}
}

// End to end through GET /permissions/availability: an OIDC deployment flags the row and names it; one without
// OIDC sign-in keeps no people to compare against and flags nothing; the read never fails on the warnings.
func TestAvailabilityWarnings_OnTheAvailabilityRead(t *testing.T) {
	byName := grant(types.CapabilitySubjectUser, "dana", capModelProvider, "corp", types.CapabilityAllow)
	get := func(t *testing.T, withOIDC bool) availabilityView {
		t.Helper()
		st := &availabilityPeopleStore{capStore: &capStore{restricted: restrictedOne(capModelProvider, "corp"), grants: []types.CapabilityGrant{byName}}, people: availabilityPeople}
		s := &Server{cfg: Config{Store: st}}
		if withOIDC {
			s.cfg.OIDC = &oidc.Authenticator{}
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/permissions/availability/"+capModelProvider+"/corp", nil)
		rc := chi.NewRouteContext()
		rc.URLParams.Add("kind", capModelProvider)
		rc.URLParams.Add("*", "corp")
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
		w := httptest.NewRecorder()
		s.handleGetAvailability(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		var v availabilityView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := get(t, true); len(v.Warnings) != 1 || v.Warnings[0].GrantID != byName.ID || v.Warnings[0].Subject != "dana" || v.Warnings[0].Kind != availabilityWarnUnknown {
		t.Fatalf("OIDC deployment: warnings = %+v; want the user-name row named", v.Warnings)
	}
	if v := get(t, false); len(v.Warnings) != 0 {
		t.Fatalf("no OIDC sign-in: warnings = %+v; want none", v.Warnings)
	}
}
