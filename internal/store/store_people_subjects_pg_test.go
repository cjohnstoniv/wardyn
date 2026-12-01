// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration test for PeopleNamedBy. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PeopleNamedBy reads both directory sources, through the real sign-in and SCIM writes: a sign-in-only person, a
// pre-created person who never signed in, one who is both, principals that differ only in case, and never a service
// principal. An identity's email is confirmed only when a login recorded it, including one SCIM recorded first; one
// only SCIM recorded is matched but unconfirmed, and a pre-created address counts, unconfirmed, only for a person
// who has never signed in.
func TestPG_PeopleNamedBy_BothSourcesCaseAndEmails(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	const iss = "https://dex.example"
	t1 := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	t2 := t1.Add(26 * time.Hour)
	login := func(principal, issuer, email string, at time.Time) store.PrincipalIdentity {
		t.Helper()
		id, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: issuer, Email: email}, at)
		if err != nil {
			t.Fatalf("login %s: %v", principal, err)
		}
		return id
	}
	scim := func(id store.PrincipalIdentity, u store.IdentityUpdate, at time.Time) {
		t.Helper()
		if _, err := st.ApplyIdentityUpdate(ctx, id.ID, u, at); err != nil {
			t.Fatalf("scim update %s: %v", id.Principal, err)
		}
	}
	// An ordinary login-source email: it matches, confirmed.
	login("00uSignIn", iss, "sam@corp.example", t1)
	login("00usignin", "https://other.example", "", t1)
	login("service:ci", iss, "", t1)
	// (c) A pre-created person who never signed in: their address is a candidate only.
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "pre-only", Email: "Pre@Corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	// A pre-created person who has signed in: the sign-in email counts, the typed one no longer does.
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "both", Email: "both-admin@corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	login("both", iss, "both@corp.example", t1)
	// (a) A login that carried no email (a real last_login_at), then SCIM fills email_lower: the address matches,
	// unconfirmed; and a pre-created address for that person is not read once they have signed in.
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "quiet", Email: "quiet-typed@corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	scim(login("quiet", iss, "", t1), store.IdentityUpdate{Emails: []string{"quiet@corp.example"}}, t2)
	// A login with an email, then one without: email_lower keeps the address the login recorded, so it stays
	// confirmed (a session from the earlier sign-in still carries it).
	login("later", iss, "later@corp.example", t1)
	login("later", iss, "", t2)
	// (b) SCIM names a new primary email after the sign-in: email_lower becomes an address SCIM recorded first.
	scim(login("scimmed", iss, "old@corp.example", t1), store.IdentityUpdate{PrimaryEmail: "new@corp.example"}, t2)
	// SCIM provisions the person before their first sign-in; the sign-in carrying the same address confirms it.
	provision := func(issuer, objectID, email string) {
		t.Helper()
		if _, _, err := st.CreateScimIdentity(ctx, issuer, "", objectID, store.IdentityUpdate{PrimaryEmail: email}, t1); err != nil {
			t.Fatalf("provision %s: %v", objectID, err)
		}
	}
	provision(iss, "oid-first", "first@corp.example")
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "scimfirst", Issuer: iss, ObjectID: "oid-first", Email: "first@corp.example"}, t2); err != nil {
		t.Fatal(err)
	}
	// One person, two identity rows with one address: confirmed on one issuer (a sign-in carried it), only
	// provisioned on the other (that sign-in carried none). The answer is one entry, confirmed.
	login("dual", iss, "dual@corp.example", t1)
	provision("https://other.example", "oid-dual", "dual@corp.example")
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "dual", Issuer: "https://other.example", ObjectID: "oid-dual"}, t2); err != nil {
		t.Fatal(err)
	}

	got, err := st.PeopleNamedBy(ctx, []string{"00usignin", "sam@corp.example", "pre@corp.example", "both", "both-admin@corp.example",
		"both@corp.example", "quiet@corp.example", "quiet-typed@corp.example", "later@corp.example", "old@corp.example",
		"new@corp.example", "first@corp.example", "dual@corp.example", "service:ci", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	want := []store.SubjectMatch{
		{Principal: "00uSignIn"}, {Principal: "00uSignIn", Email: "sam@corp.example", Confirmed: true},
		{Principal: "00usignin"},
		{Principal: "both"}, {Principal: "both", Email: "both@corp.example", Confirmed: true},
		{Principal: "dual", Email: "dual@corp.example", Confirmed: true},
		{Principal: "later", Email: "later@corp.example", Confirmed: true},
		{Principal: "pre-only", Email: "Pre@Corp.example"},
		{Principal: "quiet", Email: "quiet@corp.example"},
		{Principal: "scimfirst", Email: "first@corp.example", Confirmed: true},
		{Principal: "scimmed", Email: "new@corp.example"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("PeopleNamedBy = %+v\nwant %+v", got, want)
	}

	if got, err := st.PeopleNamedBy(ctx, nil); err != nil || got != nil {
		t.Errorf("no subjects = %v, %v; want nothing and no query", got, err)
	}
}

// A list longer than one query's batch is asked in batches: a person named only past the first batch is found, and
// one named in two batches (by sign-in id and by email) is in the answer once per way, sorted.
func TestPG_PeopleNamedBy_PastOneBatch(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "00uLate", Issuer: "https://dex.example", Email: "late@corp.example"}, time.Now().UTC().Truncate(time.Second)); err != nil {
		t.Fatal(err)
	}
	subjects := []string{"00uLate"}
	for i := range 1200 {
		subjects = append(subjects, fmt.Sprintf("nobody-%04d@corp.example", i))
	}
	subjects = append(subjects, "LATE@corp.example", "00ulate")
	got, err := st.PeopleNamedBy(ctx, subjects)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.SubjectMatch{{Principal: "00uLate"}, {Principal: "00uLate", Email: "late@corp.example", Confirmed: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("PeopleNamedBy over %d subjects = %+v, want %+v", len(subjects), got, want)
	}
}
