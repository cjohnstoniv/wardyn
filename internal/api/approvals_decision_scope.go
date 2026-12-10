// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// authorizeUserDecision is decide's step 2, the MEMBER GATE — the whole of
// it, so that "everything after this point has proven ownership" is a single
// call a reviewer can check rather than a block they must read to the end of.
// An OPERATOR passes through having read nothing from the store, which is why
// the returned rows come with a `loaded` flag instead of being assumed present:
// it reports whether BOTH ap and run were read (member path) or NEITHER
// (operator path), and the scope-gated loads downstream pay for what they need.
//
// Member: may decide only an egress_domain approval raised by a run THEY own,
// and the two tool_calls named below (an Azure DevOps escalation on their own
// run, and one MCP call on their own run). Every other credential and tool_call
// approval stays admin-only REGARDLESS of ownership: the shipped default policy
// requires approval on github_token, so letting a member self-approve their OWN
// run's credential request would self-mint a real token, and self-approving a
// tool_call re-opens exactly the allowance the clamp is
// supposed to bound — both under the SAME authority the operator's ceiling
// exists to constrain. Kind is checked before ownership so a foreign non-egress
// approval and an OWNED non-egress approval read identically (both 404, no
// existence oracle either way) — not audited: this is a foreign-shaped 404, not
// a distinct reachable-surface denial (see THREAT-MODEL.md).
//
// Then, and only then, the egress_host capability: which hosts a member may
// decide FOR THEMSELVES. Ordered last on purpose — see the block itself.
func (s *Server) authorizeUserDecision(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.ApprovalRequest, types.AgentRun, bool, bool) {
	var (
		ap  types.ApprovalRequest
		run types.AgentRun
	)
	if d, isPolicy := policyDeciderFrom(r.Context()); isPolicy { // an approval rule: approval_rules_approver.go
		return s.authorizePolicyDecision(w, r, id, d)
	}
	if s.isSecurityOperator(r.Context()) { // security tier decides any kind on any run; LOCKSTEP pair, see http.go
		return ap, run, false, true
	}
	var err error
	ap, err = s.cfg.Approvals.Get(r.Context(), id)
	if err == nil { // a unit's deciders may name this caller, or leave the owner out (deciders_resolve.go)
		if run, handled, ok := s.deciderMemberGate(w, r, id, ap); handled {
			return ap, run, ok, ok
		}
	}
	// The one tool_call a member may decide: an Azure DevOps escalation, known
	// STRUCTURALLY by its grant_id (adoEscalationScope), never by its scope.
	// One MCP call is the other, known by call_sha256 with no grant (isMCPCallRow).
	_, isADO := adoEscalationScope(ap)
	isMCP := isExactCallRow(ap) // a held kubectl write is decided as one MCP call is
	if err != nil || (ap.Kind != types.ApprovalEgressDomain && !isADO && !isMCP) {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return ap, run, false, false
	}
	var rerr error
	run, rerr = s.cfg.Store.GetRun(r.Context(), ap.RunID)
	if rerr != nil || !s.ownsRunOrAdmin(r, run) {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		if rerr == nil {
			// Audited only once the approval is confirmed to genuinely exist
			// and be decidable in kind — a run lookup failure here would be a
			// data-integrity oddity, not a clean "not owned".
			s.recordRefusal(r.Context(), r, authz.Deny(authz.ReasonNotOwner, id.String(), "").OnRun(ap.RunID))
		}
		return ap, run, false, false
	}
	if isADO || isMCP { // ownership is the whole member rule; decide() holds the ADO ceiling and the MCP once
		return ap, run, true, true
	}

	// The egress_host capability, LAST — after kind and ownership are both
	// proven, so it can never become the existence oracle the two 404s above
	// exist to deny: a member who reaches this line already knows the approval
	// is theirs and which host it asks for. That is also why the refusal is a
	// 403 rather than another byte-identical 404, exactly as resolveAlwaysTarget
	// argues for its own operator-only refusal.
	//
	// The host is the approval's OWN RequestedScope — never anything the client
	// sent — so a member cannot pick which value gets checked. An absent or
	// malformed scope resolves to "", which no allow can cover unless the admin
	// wrote a `*` grant: fail closed on a shape nobody should be deciding.
	//
	// `always` is unaffected: it stays operator-only (rule 6), so a grant here
	// never promotes a member's decision into durable workspace config.
	host := approvalHost(ap)
	allowed, cerr := s.capSeamAllowed(r.Context(), capEgressHost, host)
	if cerr != nil {
		writeServerError(w, r, "resolve capability", cerr)
		return ap, run, false, false
	}
	if !allowed {
		s.refuse(w, r, authz.Deny(authz.ReasonCapabilityEgressHost, id.String(), "you are not granted egress host "+host+
			" — an admin decides this one, or can grant it to you").OnRun(ap.RunID).With("host", host))
		return ap, run, false, false
	}
	return ap, run, true, true
}

// validateDecisionScope is scope rules 1–3 — the ones that read ONLY the body.
// Kept together and kept row-free on purpose: a 400 from here discriminates
// nothing, so these three are the only scope rules whose position is not itself
// a security argument. They still run AFTER the member gate, and rules 4–7 —
// which read the approval / run / workspace — must (see decide's own comment).
//
// Rule 1 — garbage at the write boundary, the same place FirstUseMode.Valid is
// enforced. Runtime reads still fail closed via Normalize().
//
// Rules 2 and 3 — `until` and decision_expires_at imply each other, BOTH
// directions. An expiry on a non-until scope is never silently ignored: a
// client that sent one believes the grant is time-boxed, and it would not be.
func validateDecisionScope(w http.ResponseWriter, scope types.ApprovalScope, expiresAt *time.Time) bool {
	if !scope.Valid() {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidDecisionScope, "invalid decision_scope (once|run|until|always)")
		return false
	}
	switch {
	case scope == types.ScopeUntil:
		now := time.Now()
		switch {
		case expiresAt == nil:
			writeErrorReason(w, http.StatusBadRequest, reasonDecisionScopeUntilNeedsExpiry, "decision_scope until requires decision_expires_at")
			return false
		case !expiresAt.After(now):
			writeErrorReason(w, http.StatusBadRequest, reasonDecisionExpiryInPast, "decision_expires_at is in the past")
			return false
		case expiresAt.After(now.Add(maxDecisionUntil)):
			writeErrorReason(w, http.StatusBadRequest, reasonDecisionExpiryTooFar, "decision_expires_at is more than 30d out — use always for a permanent decision")
			return false
		}
	case expiresAt != nil:
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionExpiryWithoutUntil, "decision_expires_at is only valid with decision_scope until")
		return false
	}
	return true
}

// resolveAlwaysTarget is scope rules 5–7: everything `always` — and ONLY
// `always` — has to establish before Decide() makes the decision permanent. It
// returns the workspace the write-back will persist to, or false having already
// answered the request. It owns the whole `always` pre-flight so the two facts
// that make it correct stay adjacent: the caller's role is checked before any
// run state is read, and EVERY refusal in here is still a 4xx/5xx that leaves
// the approval PENDING and re-decidable.
//
// run/haveRun carry whatever the member gate already loaded — an operator
// arrives with haveRun false and pays for the GetRun here, on the one scope
// that genuinely needs it.
func (s *Server) resolveAlwaysTarget(w http.ResponseWriter, r *http.Request, ap types.ApprovalRequest, run types.AgentRun, haveRun, approve bool) (uuid.UUID, bool) {
	// Rule 6 FIRST — `always` is operator-only. The approve/deny routes live on
	// the MEMBER group, so without this a member self-grants a permanent
	// workspace allowlist entry through the approval queue: a back door around
	// PUT /workspaces/{id}/approved-egress, which is operator-gated on this
	// exact predicate.
	//
	// Authorization before validation, deliberately. Rule 5 below answers 400
	// with "this run references no onboarded workspace" — a fact about the run's
	// configuration. Running it first would hand that answer to a caller who is
	// not permitted to use this scope at all, and would make the reply depend on
	// run state rather than on the caller's role. Both orders are defensible for
	// THIS field (the member already owns the run, so nothing here is secret),
	// but ordering by "can you do this at all?" before "is your request
	// well-formed?" is the rule that keeps working when a later validation step
	// touches something the caller genuinely cannot see.
	//
	// 403, NOT the byte-identical 404 the member gate uses. Those 404s exist to
	// deny an existence oracle; by HERE the caller has already proven the
	// approval exists, is egress_domain, and is on a run they own, so a 403
	// discloses nothing they do not already know — while a 404 would read as
	// "your own approval vanished". Do not "fix" this back.
	if !s.isSecurityOperator(r.Context()) { // LOCKSTEP with authorizeUserDecision; see http.go
		// Audited, like every other member denial on this path (the capability
		// refusal above and the four-eyes one below both write this row): a
		// member reaching for `always` is reaching for a permanent workspace
		// allowlist entry through the approval queue, which is the back door
		// rule 6 exists to close, and a closed door nobody records is a door
		// nobody can prove was tried. security_admin_surface is the reason for
		// this predicate — the same one requireSecurityOperator writes.
		// The datum carries the user_view MARKER (internal/authz.Datum): an
		// admin in the user view reaching for `always` on their OWN run is the
		// walk the member Getting Started card invites.
		s.refuse(w, r, authz.Deny(authz.ReasonSecurityAdminSurface, ap.ID.String(), "decision_scope always is operator-only").OnRun(ap.RunID))
		return uuid.Nil, false
	}

	// Rule 5 — `always` writes to a WORKSPACE, so the run must resolve to one.
	// s.cfg.Store is nilable throughout this package (learnVerifyEgress guards
	// it for the same reason), and a backend that cannot resolve the linkage
	// cannot serve this scope at all.
	if s.cfg.Store == nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonDecisionScopeAlwaysUnavailable, "decision_scope always is unavailable on this backend")
		return uuid.Nil, false
	}
	if !haveRun {
		var err error
		if run, err = s.cfg.Store.GetRun(r.Context(), ap.RunID); err != nil {
			// Reject, never fall through: falling through would persist `always`
			// on the approval row with no workspace resolved and no durable
			// write — a permanent grant that exists only in the UI.
			writeServerError(w, r, "resolve run for always", err)
			return uuid.Nil, false
		}
	}
	// The tie-break is spelled out because WorkspaceIDs[0] is undefined on
	// exactly the path that matters most: a record/verify run launches with
	// first_use_approval=wait_for_review and therefore raises egress approvals BY
	// CONSTRUCTION, yet newWorkspaceStepRun leaves WorkspaceIDs empty and sets
	// only the TRUSTED WorkspaceID. WorkspaceIDs[0] is the documented PRIMARY
	// (referencedWorkspaces builds the slice in a stable order — mounts, then
	// repos, deduped) and the same entry that drives image selection, so "first"
	// is deterministic and explainable in copy. No workspace_id body field and
	// no picker: a documented default beats a new wire field plus a new control
	// for a case that is rare and reversible via the
	// denied-egress/approved-egress PUTs.
	target := primaryWorkspace(run)
	if target == uuid.Nil {
		// "no recorded workspace link", not "references no workspace": a run
		// created before migration 0041 has a NULL workspace_ids even when it
		// referenced one — the server only knows what was recorded.
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysNoWorkspaceLink, "always needs a workspace: this run has no recorded workspace link")
		return uuid.Nil, false
	}

	// Rule 7 — host shape, then the reject set for THIS DIRECTION. Both are
	// checked here, before Decide(), because this is the last moment a 4xx is
	// still meaningful.
	host := approvalHost(ap)
	if !hostrules.ValidApprovedHost(host) {
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysInvalidHost,
			"invalid domain (plain lowercase host, no scheme/port/wildcard): "+host)
		return uuid.Nil, false
	}
	// A host in a spelling the proxy refuses in every request, which a sidecar that lies or one older than
	// step 0 can raise: written to the workspace, it would stop each of its runs at load.
	if err := proxy.ValidConfigHost(host); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysInvalidHost, "host "+err.Error()+"; decide it run or once instead")
		return uuid.Nil, false
	}
	ws, err := s.cfg.Store.GetWorkspace(r.Context(), target)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysWorkspaceGone, "always needs a workspace: this run's workspace no longer exists")
			return uuid.Nil, false
		}
		writeServerError(w, r, "resolve workspace for always", err)
		return uuid.Nil, false
	}
	if approve {
		if _, dead := s.approveAlwaysRejects(r.Context(), ws)[host]; dead {
			// The reason list is deliberately hedged rather than enumerated.
			// promoteSkipHosts carries the model-provider and clone hosts VERBATIM
			// from the ceiling, so on the wildcard ceiling the product itself
			// recommends ("*.anthropic.com") a CONCRETE model-provider host is not
			// in this set at all — naming it unconditionally would tell the
			// operator something that is often false.
			writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysHostBuiltin, "host "+host+" is already routed or wired in by construction "+
				"(git broker, control plane, or this workspace's own contract) — a permanent approved-egress entry for it is never consulted")
			return uuid.Nil, false
		}
	} else if msg := s.denyAlwaysReject(r.Context(), ws, host); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionAlwaysHostDenied, msg)
		return uuid.Nil, false
	}
	return target, true
}
