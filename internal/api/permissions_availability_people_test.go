// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// availabilityPeopleStore is capStore with the identities an OIDC deployment keeps. PeopleNamedBy answers as the PG
// query does: case-insensitive candidates, service principals left out.
type availabilityPeopleStore struct {
	*capStore
	people []store.SubjectMatch
	asked  [][]string
	err    error
}

func (s *availabilityPeopleStore) PeopleNamedBy(_ context.Context, subjects []string) ([]store.SubjectMatch, error) {
	s.asked = append(s.asked, subjects)
	if s.err != nil {
		return nil, s.err
	}
	var out []store.SubjectMatch
	for _, m := range s.people {
		key := m.Principal
		if m.Email != "" {
			key = m.Email
		}
		for _, sub := range subjects {
			if strings.EqualFold(key, sub) {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

var _ store.PeopleSubjectStore = (*availabilityPeopleStore)(nil)

// The identities, as PeopleNamedBy answers them: a sign-in-only person (no people row), a pair whose principals
// differ only in case, an email two people signed in with, a person whose sign-in id is an email address another
// person signed in with, an address only the directory holds (SCIM wrote it, or a pre-created person's), and an
// address one person signed in with that the directory also holds for another.
var availabilityPeople = []store.SubjectMatch{
	{Principal: "00u1a2b3c4"}, {Principal: "00u1a2b3c4", Email: "dana@example.com", Confirmed: true},
	{Principal: "00u9z8y7x6"}, {Principal: "00u9z8y7x6", Email: "lee@example.com", Confirmed: true},
	{Principal: "00uCase"}, {Principal: "00ucase"},
	{Principal: "00u5shared"}, {Principal: "00u5shared", Email: "team@example.com", Confirmed: true},
	{Principal: "00u6shared"}, {Principal: "00u6shared", Email: "team@example.com", Confirmed: true},
	{Principal: "pat@example.com"},
	{Principal: "00u7pat"}, {Principal: "00u7pat", Email: "pat@example.com", Confirmed: true},
	{Principal: "00u8kim"}, {Principal: "00u8kim", Email: "kim@example.com"},
	{Principal: "00u9ray"}, {Principal: "00u9ray", Email: "ray@example.com", Confirmed: true},
	{Principal: "pre-ray", Email: "ray@example.com"},
}

// A user row is checked as capabilitySubjects matches it: a principal (in any case) is fine; a name off the People
// page is no one; an email is fine only when sign-in vouches for email; a subject naming two people says so.
func TestAvailabilityWarnings_UserRowsAgainstPeople(t *testing.T) {
	byPrincipal := grant(types.CapabilitySubjectUser, "00U1A2B3C4", capModelProvider, "corp", types.CapabilityAllow)
	byName := grant(types.CapabilitySubjectUser, "dana", capModelProvider, "corp", types.CapabilityAllow)
	byEmail := grant(types.CapabilitySubjectUser, "lee@example.com", capModelProvider, "corp", types.CapabilityAllow)
	shared := grant(types.CapabilitySubjectUser, "team@example.com", capModelProvider, "corp", types.CapabilityAllow)
	caseTwins := grant(types.CapabilitySubjectUser, "00ucase", capModelProvider, "corp", types.CapabilityAllow)
	ownEmail := grant(types.CapabilitySubjectUser, "dana@example.com", capModelProvider, "corp", types.CapabilityAllow)
	overlap := grant(types.CapabilitySubjectUser, "pat@example.com", capModelProvider, "corp", types.CapabilityAllow)
	service := grant(types.CapabilitySubjectUser, types.ServicePrincipalPrefix+"ci", capModelProvider, "corp", types.CapabilityAllow)
	typ := grant(types.CapabilitySubjectUserType, "developer", capModelProvider, "corp", types.CapabilityAllow)
	directoryOnly := grant(types.CapabilitySubjectUser, "kim@example.com", capModelProvider, "corp", types.CapabilityAllow)
	oneConfirmed := grant(types.CapabilitySubjectUser, "ray@example.com", capModelProvider, "corp", types.CapabilityAllow)
	allowed := []types.CapabilityGrant{byPrincipal, byName, byEmail, shared, caseTwins, ownEmail, overlap, directoryOnly, oneConfirmed, service, typ}

	check := func(t *testing.T, got, want []availabilityWarning) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("warnings = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("warning %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	}
	// Email untrusted: an email row grants nothing, so the overlap row is the one person whose sign-in id it is.
	check(t, userGrantWarnings(allowed, availabilityPeople, false), []availabilityWarning{
		{GrantID: byName.ID, Subject: "dana", Kind: availabilityWarnUnknown},
		{GrantID: byEmail.ID, Subject: "lee@example.com", Kind: availabilityWarnUnverifiedEmail},
		{GrantID: shared.ID, Subject: "team@example.com", Kind: availabilityWarnUnverifiedEmail},
		{GrantID: caseTwins.ID, Subject: "00ucase", Kind: availabilityWarnSeveral},
		{GrantID: ownEmail.ID, Subject: "dana@example.com", Kind: availabilityWarnUnverifiedEmail},
		{GrantID: directoryOnly.ID, Subject: "kim@example.com", Kind: availabilityWarnUnverifiedEmail},
		{GrantID: oneConfirmed.ID, Subject: "ray@example.com", Kind: availabilityWarnUnverifiedEmail},
	})
	// Email trusted: a person's own sign-in id and email count once; one person's sign-in id that is another's
	// email grants both, and says so although a sign-in id matched. An address no sign-in confirmed is still a
	// record that may match: alone it is email_unconfirmed, and beside another person's confirmed one it makes two.
	check(t, userGrantWarnings(allowed, availabilityPeople, true), []availabilityWarning{
		{GrantID: byName.ID, Subject: "dana", Kind: availabilityWarnUnknown},
		{GrantID: shared.ID, Subject: "team@example.com", Kind: availabilityWarnSeveral},
		{GrantID: caseTwins.ID, Subject: "00ucase", Kind: availabilityWarnSeveral},
		{GrantID: overlap.ID, Subject: "pat@example.com", Kind: availabilityWarnSeveral},
		{GrantID: directoryOnly.ID, Subject: "kim@example.com", Kind: availabilityWarnEmailUnconfirmed},
		{GrantID: oneConfirmed.ID, Subject: "ray@example.com", Kind: availabilityWarnSeveral},
	})
	// No identities at all: every person row is unknown, rather than no warning.
	check(t, userGrantWarnings([]types.CapabilityGrant{byName}, nil, true), []availabilityWarning{
		{GrantID: byName.ID, Subject: "dana", Kind: availabilityWarnUnknown},
	})
}

// End to end through GET /permissions/availability: an OIDC deployment flags the row and names it; one without
// OIDC sign-in keeps no people to compare against and flags nothing; the read never fails on the warnings.
func TestAvailabilityWarnings_OnTheAvailabilityRead(t *testing.T) {
	byName := grant(types.CapabilitySubjectUser, "dana", capModelProvider, "corp", types.CapabilityAllow)
	byName2 := grant(types.CapabilitySubjectUser, "00u1a2b3c4", capModelProvider, "corp", types.CapabilityAllow)
	var lookups [][]string
	get := func(t *testing.T, withOIDC bool) availabilityView {
		t.Helper()
		st := &availabilityPeopleStore{capStore: &capStore{restricted: restrictedOne(capModelProvider, "corp"), grants: []types.CapabilityGrant{byName, byName2}}, people: availabilityPeople}
		defer func() { lookups = st.asked }()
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
	// One lookup, for the listed subjects only, never the whole directory.
	if len(lookups) != 1 || len(lookups[0]) != 2 || lookups[0][0] != "dana" || lookups[0][1] != "00u1a2b3c4" {
		t.Errorf("lookups = %v; want one naming the two listed subjects", lookups)
	}
	if v := get(t, false); len(v.Warnings) != 0 || len(lookups) != 0 {
		t.Fatalf("no OIDC sign-in: warnings = %+v, lookups %v; want none", v.Warnings, lookups)
	}
}

// The early returns of availabilityUserWarnings, each pinned: a failed lookup is logged and the read still answers
// with its rows; a store without the lookup warns about nothing; a list with no person rows asks nothing.
func TestAvailabilityWarnings_LookupFailsOrIsAbsent(t *testing.T) {
	byName := grant(types.CapabilitySubjectUser, "dana", capModelProvider, "corp", types.CapabilityAllow)
	typ := grant(types.CapabilitySubjectUserType, "developer", capModelProvider, "corp", types.CapabilityAllow)
	withOIDC := func(st store.Store) *Server {
		s := &Server{cfg: Config{Store: st}}
		s.cfg.OIDC = &oidc.Authenticator{}
		return s
	}
	ctx := context.Background()

	failing := &availabilityPeopleStore{capStore: &capStore{}, people: availabilityPeople, err: errors.New("pg down")}
	if got := withOIDC(failing).availabilityUserWarnings(ctx, []types.CapabilityGrant{byName}); got != nil || len(failing.asked) != 1 {
		t.Fatalf("a failed lookup: warnings %+v after %d lookups; want none after one", got, len(failing.asked))
	}
	if got := withOIDC(&capStore{}).availabilityUserWarnings(ctx, []types.CapabilityGrant{byName}); got != nil {
		t.Fatalf("a store without PeopleNamedBy: warnings %+v; want none", got)
	}
	quiet := &availabilityPeopleStore{capStore: &capStore{}, people: availabilityPeople}
	if got := withOIDC(quiet).availabilityUserWarnings(ctx, []types.CapabilityGrant{typ}); got != nil || len(quiet.asked) != 0 {
		t.Fatalf("no person rows: warnings %+v after %d lookups; want none and no lookup", got, len(quiet.asked))
	}
	// And the failed lookup never fails the availability read itself.
	r := httptest.NewRequest(http.MethodGet, "/api/v1/permissions/availability/"+capModelProvider+"/corp", nil)
	rc := chi.NewRouteContext()
	rc.URLParams.Add("kind", capModelProvider)
	rc.URLParams.Add("*", "corp")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	failing.capStore = &capStore{restricted: restrictedOne(capModelProvider, "corp"), grants: []types.CapabilityGrant{byName}}
	w := httptest.NewRecorder()
	withOIDC(failing).handleGetAvailability(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"allowed_by"`) || strings.Contains(w.Body.String(), `"warnings"`) {
		t.Fatalf("a failed lookup on the read: %d %s; want 200 with the rows and no warnings", w.Code, w.Body.String())
	}
}
