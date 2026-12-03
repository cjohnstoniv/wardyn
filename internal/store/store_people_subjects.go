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
// people directory (ListPeopleDirectory): every identity that has signed in or been provisioned
// (principal_identities) and every person an admin set up beforehand (people).
type SubjectMatch struct {
	Principal string
	// Email is the address the row matched by, "" when it matched by principal.
	Email string
	// Confirmed reports that a sign-in carried Email: it is the identity's email_lower and a login recorded it
	// (principal_identity_aliases source 'login'; a login marks an address SCIM recorded first as its own), so a
	// session of theirs is compared against it (capabilitySubjects). Unconfirmed is an address only the directory
	// vouches for so far: an email_lower SCIM recorded that no sign-in has carried yet, or a pre-created
	// people.email of a person who has never signed in. A pre-created people.email of a person who has signed in is not read: their sign-in
	// email is the one a session carries. A portal person's display_email is never a grant subject and is not read.
	Confirmed bool
}

// PeopleSubjectStore answers which known people a list of `user` subjects names, for the availability read's
// warnings. Optional, like PeopleDirectoryStore.
type PeopleSubjectStore interface {
	// PeopleNamedBy returns every person whose principal or stored email equals one of subjects, compared
	// case-insensitively; the caller compares the canonical forms exactly. A service: principal is no person and
	// is never returned. The answer is sorted by principal then email, byte-wise, one entry per pair (confirmed
	// when any source confirms it).
	PeopleNamedBy(ctx context.Context, subjects []string) ([]SubjectMatch, error)
}

var _ PeopleSubjectStore = PG{}

// subjectLookupBatch is how many subjects one PeopleNamedBy query takes; a longer list is asked in batches, so a
// resource with many person rows still gets every warning.
const subjectLookupBatch = 500

const peopleNamedBy = `
WITH s AS (SELECT DISTINCT lower(v) AS v FROM unnest($1::text[]) AS v)
SELECT principal, email, confirmed FROM (
  SELECT principal, '' AS email, false AS confirmed FROM principal_identities
   WHERE principal IS NOT NULL AND lower(principal) IN (SELECT v FROM s)
  UNION
  SELECT principal, '', false FROM people WHERE lower(principal) IN (SELECT v FROM s)
  UNION
  SELECT pi.principal, pi.email_lower, EXISTS (
           SELECT 1 FROM principal_identity_aliases a
            WHERE a.identity_id = pi.id AND a.kind = 'email' AND a.value_lower = pi.email_lower AND a.source = 'login')
    FROM principal_identities pi
   WHERE pi.principal IS NOT NULL AND pi.email_lower <> '' AND lower(pi.email_lower) IN (SELECT v FROM s)
  UNION
  SELECT p.principal, p.email, false FROM people p
   WHERE p.email <> '' AND lower(p.email) IN (SELECT v FROM s)
     AND NOT EXISTS (SELECT 1 FROM principal_identities i WHERE i.principal = p.principal)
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
			return m, r.Scan(&m.Principal, &m.Email, &m.Confirmed)
		})
		if err != nil {
			return nil, fmt.Errorf("store: people named by subjects: %w", err)
		}
		out = append(out, got...)
	}
	// Confirmed first within a pair, so the compaction keeps the confirmed entry.
	slices.SortFunc(out, func(a, b SubjectMatch) int {
		return cmp.Or(strings.Compare(a.Principal, b.Principal), strings.Compare(a.Email, b.Email), cmpConfirmedFirst(a, b))
	})
	return slices.CompactFunc(out, func(a, b SubjectMatch) bool { return a.Principal == b.Principal && a.Email == b.Email }), nil
}

func cmpConfirmedFirst(a, b SubjectMatch) int {
	switch {
	case a.Confirmed == b.Confirmed:
		return 0
	case a.Confirmed:
		return -1
	}
	return 1
}
