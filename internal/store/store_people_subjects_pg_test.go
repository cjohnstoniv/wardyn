// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration test for PeopleNamedBy. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PeopleNamedBy reads both directory sources: a sign-in-only person with no people row, a pre-created person who
// never signed in, one who is both, an email recorded by a sign-in and one an admin typed, principals that differ
// only in case, and never a service principal or an alias the person no longer signs in with.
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

	got, err := st.PeopleNamedBy(ctx, []string{"00usignin", "sam@corp.example", "pre@corp.example", "both", "both-admin@corp.example",
		"both@corp.example", "service:ci", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	want := []store.SubjectMatch{
		{Principal: "00uSignIn"}, {Principal: "00uSignIn", Email: "sam@corp.example"},
		{Principal: "00usignin"},
		{Principal: "both"}, {Principal: "both", Email: "both-admin@corp.example"}, {Principal: "both", Email: "both@corp.example"},
		{Principal: "pre-only", Email: "Pre@Corp.example"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("PeopleNamedBy = %+v\nwant %+v", got, want)
	}

	if got, err := st.PeopleNamedBy(ctx, nil); err != nil || got != nil {
		t.Errorf("no subjects = %v, %v; want nothing and no query", got, err)
	}
	if _, err := st.PeopleNamedBy(ctx, make([]string, 1001)); err == nil {
		t.Error("an oversize lookup was answered")
	}
}
