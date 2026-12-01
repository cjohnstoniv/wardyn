// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SubjectMatch is one known person a capability `user` subject names, read from the same two sources as the
// people directory (ListPeopleDirectory): every identity that has signed in (principal_identities) and every
// person an admin set up beforehand (people).
type SubjectMatch struct {
	Principal string
	// Email is the address the row matched by, "" when it matched by principal. For a person who has signed in it
	// is an email a sign-in recorded (principal_identities.email_lower, one per issuer), the email a session of
	// theirs carries and a `user` row is compared against (capabilitySubjects). A pre-created people.email counts
	// only for a person no sign-in has recorded an email for: it is what an admin expects, not what sign-in says,
	// and once a sign-in records one, that replaces it. A portal person's display_email is never a grant subject, so it is not read.
	Email string
}

// PeopleSubjectStore answers which known people a list of `user` subjects names, for the availability read's
// warnings. Optional, like PeopleDirectoryStore.
type PeopleSubjectStore interface {
	// PeopleNamedBy returns every person whose principal or matchable email equals one of subjects, compared
	// case-insensitively; the caller compares the canonical forms exactly. A service: principal is no person and
	// is never returned. The answer is sorted by principal then email, byte-wise, without duplicates.
	PeopleNamedBy(ctx context.Context, subjects []string) ([]SubjectMatch, error)
}

var _ PeopleSubjectStore = PG{}

// subjectLookupBatch is how many subjects one PeopleNamedBy query takes; a longer list is asked in batches, so a
// resource with many person rows still gets every warning.
const subjectLookupBatch = 500

const peopleNamedBy = `
WITH s AS (SELECT DISTINCT lower(v) AS v FROM unnest($1::text[]) AS v)
SELECT principal, email FROM (
  SELECT principal, '' AS email FROM principal_identities WHERE principal IS NOT NULL AND lower(principal) IN (SELECT v FROM s)
  UNION
  SELECT principal, email_lower FROM principal_identities
   WHERE principal IS NOT NULL AND email_lower <> '' AND lower(email_lower) IN (SELECT v FROM s)
  UNION
  SELECT principal, '' FROM people WHERE lower(principal) IN (SELECT v FROM s)
  UNION
  SELECT p.principal, p.email FROM people p
   WHERE p.email <> '' AND lower(p.email) IN (SELECT v FROM s)
     AND NOT EXISTS (SELECT 1 FROM principal_identities i WHERE i.principal = p.principal AND i.email_lower <> '')
) m WHERE NOT starts_with(lower(principal), 'service:')`

func (s PG) PeopleNamedBy(ctx context.Context, subjects []string) ([]SubjectMatch, error) {
	seen := map[string]bool{}
	var keys []string
	for _, sub := range subjects {
		if k := strings.ToLower(sub); k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	var out []SubjectMatch
	for batch := range slices.Chunk(keys, subjectLookupBatch) {
		rows, err := s.Pool.Query(ctx, peopleNamedBy, batch)
		if err != nil {
			return nil, fmt.Errorf("store: people named by subjects: %w", err)
		}
		got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SubjectMatch, error) {
			var m SubjectMatch
			return m, r.Scan(&m.Principal, &m.Email)
		})
		if err != nil {
			return nil, fmt.Errorf("store: people named by subjects: %w", err)
		}
		out = append(out, got...)
	}
	slices.SortFunc(out, func(a, b SubjectMatch) int {
		return cmp.Or(strings.Compare(a.Principal, b.Principal), strings.Compare(a.Email, b.Email))
	})
	return slices.Compact(out), nil
}
