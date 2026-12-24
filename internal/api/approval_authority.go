// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// deciderAuthorityCapped reports whether a decider basis is one a unit's deciders rule gives a person by their
// place in the unit (unit_admins) or a group (group:<name>). Those deciders approve an egress host only within
// their own egress_host grant (#4073). The owner meets the grant in resolveDecider already; the security tier,
// the admin token and an approval rule are not capped (the security tier writes the grants).
func deciderAuthorityCapped(basis string) bool {
	if strings.HasPrefix(basis, deciderBasisUnitAdminOf) {
		return true
	}
	_, ok := types.DeciderGroupOf(basis)
	return ok
}

// isEgressDecision reports whether approving ap opens network egress to approvalHost(ap): an egress_domain
// approval, or a host rule hold, which deciderKindOf already gives the egress_domain deciders. Every egress_host
// grant check keys on it, so the two shapes meet the same grant.
func isEgressDecision(ap types.ApprovalRequest) bool {
	return ap.Kind == types.ApprovalEgressDomain || isHostCallRow(ap)
}

// authorityAlert is the approval.authority.alert a decision owes under WARDYN_IDENTITY_NARROWING=audit: none,
// a host the decider's egress_host grants do not cover, or a grant that could not be read (unchecked).
type authorityAlert string

const (
	authorityAlertNone      authorityAlert = ""
	authorityAlertUncovered authorityAlert = "uncovered"
	authorityAlertUnchecked authorityAlert = "unchecked"
)

// deciderForDecideWithAuthority is deciderForDecide followed by admitDeciderAuthority, so decide takes both
// with one refusal branch. It answers the verdict, the scope, and the host an audit alert names with the alert
// owed.
func (s *Server) deciderForDecideWithAuthority(w http.ResponseWriter, r *http.Request, id uuid.UUID, ap types.ApprovalRequest, run *types.AgentRun, haveRun *bool, scope types.ApprovalScope, approve bool) (deciderVerdict, types.ApprovalScope, string, authorityAlert, bool) {
	dv, scope, ok := s.deciderForDecide(w, r, id, ap, run, haveRun, scope)
	if !ok {
		return dv, scope, "", authorityAlertNone, false
	}
	alertHost, alert, ok := s.admitDeciderAuthority(w, r, id, ap, dv, approve)
	return dv, scope, alertHost, alert, ok
}

// admitDeciderAuthority caps a unit or group decider's approve of an egress decision by their own egress_host
// grant on the approval's host, the check the run's owner meets in resolveDecider and a member meets with no
// rule in authorizeUserDecision. The host is the approval's own RequestedScope, never the body; an absent or
// malformed one is "", which only a `*` grant covers. A deny narrows and never meets this grant; the rule's
// max_scope still caps its scope (capScopeToRule). With egress_host
// unenforced and no rows the grant answers true, so a deployment that never wrote one sees no change.
//
// ok is false only after it has written the refusal. Under WARDYN_IDENTITY_NARROWING=audit a gap answers
// authorityAlertUncovered with the host, "" included: the decision goes ahead and the caller writes
// approval.authority.alert once it is made. Under enforce the gap is refused before the one-way line, so the
// approval stays PENDING. A capability read error refuses under enforce; under audit it is logged and the
// decision goes ahead with authorityAlertUnchecked, so the trail says the grant was never checked.
func (s *Server) admitDeciderAuthority(w http.ResponseWriter, r *http.Request, id uuid.UUID, ap types.ApprovalRequest, dv deciderVerdict, approve bool) (alertHost string, alert authorityAlert, ok bool) {
	if !approve || !isEgressDecision(ap) || !deciderAuthorityCapped(dv.basis) {
		return "", authorityAlertNone, true
	}
	enforce := identityNarrowingEnforced()
	host := approvalHost(ap)
	allowed, err := s.capSeamAllowed(r.Context(), capEgressHost, host)
	if err != nil {
		if enforce {
			writeServerError(w, r, "resolve capability", err)
			return "", authorityAlertNone, false
		}
		slog.WarnContext(r.Context(), "api: decider authority not checked; the decision goes ahead",
			"approval_id", id, "basis", dv.basis, "err", err)
		return host, authorityAlertUnchecked, true
	}
	if allowed {
		return "", authorityAlertNone, true
	}
	if !enforce {
		return host, authorityAlertUncovered, true
	}
	s.refuse(w, r, authz.Deny(authz.ReasonCapabilityEgressHost, id.String(), "you are not granted egress host "+host+
		" — an admin decides this one, or can grant it to you").OnRun(ap.RunID).With("host", host).With("basis", dv.basis))
	return "", authorityAlertNone, false
}

// recordDeciderAuthorityAlert writes approval.authority.alert for a decision admitDeciderAuthority let through
// under audit: the decider approved a host their own egress_host grants do not cover, or whose grant could not
// be read (unchecked), and the approval stands. It writes nothing when no alert is owed.
func (s *Server) recordDeciderAuthorityAlert(r *http.Request, runID uuid.UUID, id uuid.UUID, dv deciderVerdict, host string, alert authorityAlert) {
	if alert == authorityAlertNone {
		return
	}
	data := map[string]any{"approval_id": id.String(), "basis": dv.basis, "host": host, "mode": identityNarrowingMode()}
	if alert == authorityAlertUnchecked {
		data["unchecked"] = true
	}
	actorType, actor := actorFromRequest(r)
	s.recordAudit(r.Context(), s.auditEvent(&runID, actorType, actor, "approval.authority.alert", id.String(), "success", mustJSON(data)))
}
