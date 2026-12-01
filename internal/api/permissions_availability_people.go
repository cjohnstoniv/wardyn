// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An availability read's warnings: a `user` allow row that no person the deployment knows can match. A run, a
// launch and every other capability door match a `user` row against the caller's principal and email
// (capabilitySubjects), never a display name, so a row written for something else, a user name off the People
// page for one, reads as "no such provider" even to the person it was meant for. The row is not rewritten and
// the matcher is not widened: the warning names the row, and the console offers to replace it.
const (
	// availabilityWarnUnknown: the subject is no known person's principal or email. It may be someone who has
	// not signed in yet; otherwise the row never matches.
	availabilityWarnUnknown = "unknown_person"
	// availabilityWarnUnverifiedEmail: the subject is only a known person's email, and sign-in does not vouch for
	// email, so the allow grants nothing (unverifiedEmailAllow).
	availabilityWarnUnverifiedEmail = "unverified_email"
)

// availabilityWarning is one flagged AllowedBy row. Principal, when set, is the one known person whose email the
// subject is: the subject a run would match. It is what GET /people already shows the same securityOps caller.
type availabilityWarning struct {
	GrantID   uuid.UUID `json:"grant_id"`
	Subject   string    `json:"subject"`
	Kind      string    `json:"kind"`
	Principal string    `json:"principal,omitempty"`
}

// availabilityUserWarnings flags the user rows in allowed against the deployment's people. Only an OIDC deployment
// keeps a row per person who signs in, so a store with no people, or a deployment without OIDC sign-in, warns about
// nothing rather than about every row. The warnings are advice: a people read that fails is logged and the
// availability read still answers.
func (s *Server) availabilityUserWarnings(ctx context.Context, allowed []types.CapabilityGrant) []availabilityWarning {
	if s.cfg.OIDC == nil || !hasUserGrant(allowed) {
		return nil
	}
	ps, ok := s.cfg.Store.(store.PersonStore)
	if !ok {
		return nil
	}
	people, err := ps.ListPeople(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: reading people for the availability warnings failed", "err", err)
		return nil
	}
	if len(people) == 0 {
		return nil
	}
	return userGrantWarnings(allowed, people, s.emailTrusted() || s.cfg.UnverifiedEmailCapGrantsMatch)
}

func hasUserGrant(gs []types.CapabilityGrant) bool {
	for _, g := range gs {
		if g.SubjectType == types.CapabilitySubjectUser {
			return true
		}
	}
	return false
}

// userGrantWarnings compares each user row's subject as capabilitySubjects does, through
// types.CanonicalUserSubject: a principal always matches; an email matches only when emailMatches (sign-in
// vouches for email, or the operator lets unverified email grant).
func userGrantWarnings(allowed []types.CapabilityGrant, people []types.Person, emailMatches bool) []availabilityWarning {
	principals := map[string]bool{}
	byEmail := map[string][]string{}
	for _, p := range people {
		principals[types.CanonicalUserSubject(p.Principal)] = true
		if e := types.CanonicalUserSubject(p.Email); e != "" {
			byEmail[e] = append(byEmail[e], p.Principal)
		}
	}
	var out []availabilityWarning
	for _, g := range allowed {
		sub := types.CanonicalUserSubject(g.Subject)
		if g.SubjectType != types.CapabilitySubjectUser || sub == "" || principals[sub] || strings.HasPrefix(sub, types.ServicePrincipalPrefix) {
			continue
		}
		owners := byEmail[sub]
		if len(owners) > 0 && emailMatches {
			continue
		}
		w := availabilityWarning{GrantID: g.ID, Subject: g.Subject, Kind: availabilityWarnUnknown}
		if len(owners) > 0 {
			w.Kind = availabilityWarnUnverifiedEmail
		}
		if len(owners) == 1 {
			w.Principal = owners[0]
		}
		out = append(out, w)
	}
	return out
}
