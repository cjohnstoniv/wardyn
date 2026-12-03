// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An availability read's warnings: a `user` allow row that no person the deployment knows can match. A run, a
// launch and every other capability door match a `user` row against the caller's principal and email
// (capabilitySubjects), never a display name, so a row written for something else, a user name off the People
// page for one, reads as "no such provider" even to the person it was meant for. Nothing is rewritten and the
// matcher is not widened: the warning names the row, and the admin adds the right person and removes the row.
const (
	// availabilityWarnUnknown: the subject matches no current People record's principal or stored email. It may be
	// someone who has not signed in yet, or an address an existing session still carries after the record changed.
	availabilityWarnUnknown = "unknown_person"
	// availabilityWarnUnverifiedEmail: the subject is only a known person's email, and sign-in does not vouch for
	// email, so the allow grants nothing (unverifiedEmailAllow).
	availabilityWarnUnverifiedEmail = "unverified_email"
	// availabilityWarnSeveral: the subject names more than one known person: two principals that differ only in
	// case, an email (that sign-in vouches for) more than one person has, or one person's principal that is
	// another's email. The records say nothing of who holds a session now, so it says records, not access.
	availabilityWarnSeveral = "several_people"
	// availabilityWarnEmailUnconfirmed: the subject is only an email the directory holds for someone (an address
	// SCIM recorded, a pre-created person's who has never signed in) that no sign-in has recorded yet. A token from
	// another door may still carry it, so it says Wardyn can't confirm it, not that no one uses it.
	availabilityWarnEmailUnconfirmed = "email_unconfirmed"
)

// availabilityWarning is one flagged AllowedBy row, named by its id and subject.
type availabilityWarning struct {
	GrantID uuid.UUID `json:"grant_id"`
	Subject string    `json:"subject"`
	Kind    string    `json:"kind"`
}

// availabilityUserWarnings flags the user rows in allowed against the people the deployment knows, through the
// same identity sources GET /people lists (store.PeopleSubjectStore), in one call for the listed subjects (the
// store batches a long list, so every row is checked).
// Only a deployment with OIDC sign-in keeps those identities, so any other warns about nothing. The warnings
// are advice: a lookup that fails is logged and the availability read still answers.
func (s *Server) availabilityUserWarnings(ctx context.Context, allowed []types.CapabilityGrant) []availabilityWarning {
	if s.cfg.OIDC == nil {
		return nil
	}
	var subjects []string
	for _, g := range allowed {
		if sub := types.CanonicalUserSubject(g.Subject); userRowToCheck(g, sub) && !slices.Contains(subjects, sub) {
			subjects = append(subjects, sub)
		}
	}
	ps, ok := s.cfg.Store.(store.PeopleSubjectStore)
	if len(subjects) == 0 || !ok {
		return nil
	}
	matches, err := ps.PeopleNamedBy(ctx, subjects)
	if err != nil {
		slog.WarnContext(ctx, "api: looking up people for the availability warnings failed", "err", err)
		return nil
	}
	return userGrantWarnings(allowed, matches, s.emailTrusted() || s.cfg.UnverifiedEmailCapGrantsMatch)
}

// userRowToCheck: a user row naming a person. A service identity is no person and is not looked up.
func userRowToCheck(g types.CapabilityGrant, sub string) bool {
	return g.SubjectType == types.CapabilitySubjectUser && sub != "" && !strings.HasPrefix(sub, types.ServicePrincipalPrefix)
}

// userGrantWarnings compares each user row's subject as capabilitySubjects does, through
// types.CanonicalUserSubject. The people a row grants are the distinct principals it names: by sign-in id always,
// and by email only when a sign-in recorded the email (Confirmed) and emailMatches (sign-in
// vouches for email, or the operator lets unverified email grant). One person is fine, however many ways they
// match; more than one is several_people, even when one of them matched by sign-in id. Records that may match
// count too: more than one distinct person over every sign-in id match and, when emailMatches, every email match
// confirmed or not, is several_people as well. None granted is unverified_email when any email matched but email
// is untrusted for access (it would grant nothing even if confirmed), then email_unconfirmed when only a
// directory email matched, else unknown_person.
func userGrantWarnings(allowed []types.CapabilityGrant, matches []store.SubjectMatch, emailMatches bool) []availabilityWarning {
	var out []availabilityWarning
	for _, g := range allowed {
		sub := types.CanonicalUserSubject(g.Subject)
		if !userRowToCheck(g, sub) {
			continue
		}
		var granted, records []string
		anyEmail := false
		for _, m := range matches {
			byPrincipal := m.Email == "" && types.CanonicalUserSubject(m.Principal) == sub
			byEmail := m.Email != "" && types.CanonicalUserSubject(m.Email) == sub
			anyEmail = anyEmail || byEmail
			if (byPrincipal || (byEmail && m.Confirmed && emailMatches)) && !slices.Contains(granted, m.Principal) {
				granted = append(granted, m.Principal)
			}
			if (byPrincipal || (byEmail && emailMatches)) && !slices.Contains(records, m.Principal) {
				records = append(records, m.Principal)
			}
		}
		kind := ""
		switch {
		case len(granted) > 1 || len(records) > 1:
			kind = availabilityWarnSeveral
		case len(granted) == 1:
		case anyEmail && !emailMatches:
			kind = availabilityWarnUnverifiedEmail
		case anyEmail:
			kind = availabilityWarnEmailUnconfirmed
		default:
			kind = availabilityWarnUnknown
		}
		if kind != "" {
			out = append(out, availabilityWarning{GrantID: g.ID, Subject: g.Subject, Kind: kind})
		}
	}
	return out
}
