// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration test for PeopleNamedBy. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PeopleNamedBy reads both directory sources: a sign-in-only person with no people row, a pre-created person who
// never signed in, one who is both, principals that differ only in case, and never a service principal. A signed-in
// person is matched by the email their sign-in recorded, not the one an admin typed before it; a person not yet
// signed in is matched by the typed one.
func TestPG_PeopleNamedBy_BothSourcesCaseAndEmails(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const iss = "https://dex.example"
	exec(`INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('00uSignIn', $1, 'sam@corp.example')`, iss)
	exec(`INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('00usignin', 'https://other.example', '')`)
	exec(`INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('service:ci', $1, '')`, iss)
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "pre-only", Email: "Pre@Corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "both", Email: "both-admin@corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('both', $1, 'both@corp.example')`, iss)
	// Signed in, but no sign-in recorded an email: the typed one still counts.
	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "quiet", Email: "quiet@corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('quiet', $1, '')`, iss)

	got, err := st.PeopleNamedBy(ctx, []string{"00usignin", "sam@corp.example", "pre@corp.example", "both", "both-admin@corp.example",
		"both@corp.example", "quiet@corp.example", "service:ci", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	want := []store.SubjectMatch{
		{Principal: "00uSignIn"}, {Principal: "00uSignIn", Email: "sam@corp.example"},
		{Principal: "00usignin"},
		{Principal: "both"}, {Principal: "both", Email: "both@corp.example"},
		{Principal: "pre-only", Email: "Pre@Corp.example"},
		{Principal: "quiet", Email: "quiet@corp.example"},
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
	if _, err := pool.Exec(ctx, `INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ('00uLate', 'https://dex.example', 'late@corp.example')`); err != nil {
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
	want := []store.SubjectMatch{{Principal: "00uLate"}, {Principal: "00uLate", Email: "late@corp.example"}}
	if !slices.Equal(got, want) {
		t.Fatalf("PeopleNamedBy over %d subjects = %+v, want %+v", len(subjects), got, want)
	}
}
