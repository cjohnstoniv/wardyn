// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SubjectMatch is one known person a capability `user` subject names, read from the same two sources as the
// people directory (ListPeopleDirectory): every identity that has signed in (principal_identities) and every
// person an admin set up beforehand (people).
type SubjectMatch struct {
	Principal string
	// Email is the address the row matched by, "" when it matched by principal. Only the email a sign-in
	// recorded (principal_identities.email_lower) and an admin's pre-created people.email count. A portal
	// person's display_email is shown on People but is never a subject a grant matches, so it is not read.
	Email string
}

// PeopleSubjectStore answers which known people a list of `user` subjects names, for the availability read's
// warnings. Optional, like PeopleDirectoryStore.
type PeopleSubjectStore interface {
	// PeopleNamedBy returns every person whose principal or matchable email equals one of subjects, compared
	// case-insensitively; the caller compares the canonical forms exactly. A service: principal is no person and
	// is never returned. One query for the whole list; more than maxSubjectLookup subjects is an error.
	PeopleNamedBy(ctx context.Context, subjects []string) ([]SubjectMatch, error)
}

var _ PeopleSubjectStore = PG{}

// maxSubjectLookup bounds one PeopleNamedBy call: an availability read passes the user rows of one resource.
const maxSubjectLookup = 1000

const peopleNamedBy = `
WITH s AS (SELECT DISTINCT lower(v) AS v FROM unnest($1::text[]) AS v)
SELECT principal, '' FROM principal_identities WHERE principal IS NOT NULL AND lower(principal) IN (SELECT v FROM s)
UNION
SELECT principal, email_lower FROM principal_identities
 WHERE principal IS NOT NULL AND email_lower <> '' AND lower(email_lower) IN (SELECT v FROM s)
UNION
SELECT principal, '' FROM people WHERE lower(principal) IN (SELECT v FROM s)
UNION
SELECT principal, email FROM people WHERE email <> '' AND lower(email) IN (SELECT v FROM s)`

func (s PG) PeopleNamedBy(ctx context.Context, subjects []string) ([]SubjectMatch, error) {
	if len(subjects) == 0 {
		return nil, nil
	}
	if len(subjects) > maxSubjectLookup {
		return nil, fmt.Errorf("store: people named by subjects: %d subjects is over the %d one lookup takes", len(subjects), maxSubjectLookup)
	}
	rows, err := s.Pool.Query(ctx, `SELECT principal, email FROM (`+peopleNamedBy+`) m(principal, email)
		WHERE NOT starts_with(lower(principal), 'service:') ORDER BY principal COLLATE "C", email COLLATE "C"`, subjects)
	if err != nil {
		return nil, fmt.Errorf("store: people named by subjects: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SubjectMatch, error) {
		var m SubjectMatch
		return m, r.Scan(&m.Principal, &m.Email)
	})
	if err != nil {
		return nil, fmt.Errorf("store: people named by subjects: %w", err)
	}
	return out, nil
}
