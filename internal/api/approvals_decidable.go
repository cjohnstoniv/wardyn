// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// #1197: the hold projection (projectHolds) and the pure "could THIS
// caller decide THIS approval" predicate (mayDecide) the attention rule's row
// 8 needs. New file: approvals.go is at 985/1000 lines
// (scripts/check-file-size.sh's cap), and both of these are read-only
// mirrors of gates decide() itself owns — keeping them beside decide() would
// invite editing one copy and not the other.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// projectHolds sets Held/HeldUntil on every row in place, via approval.Hold —
// the ONE projection point for both GET /approvals (handleListApprovals's
// page functions, wrapped in approvals.go) and the attention rule below
// (which needs a run's own PENDING rows' Held/HeldUntil to pick row 8's
// kind/by). A decided row (Hold's own state gate) leaves both fields at
// their zero value, which is exactly "no hold" — nothing to clear here.
// Hold is read at the database's now (boundNow), the clock that stamps
// requested_at and the rejoin the hold is measured from.
func (s *Server) projectHolds(ctx context.Context, rows []types.ApprovalRequest) {
	if len(rows) == 0 {
		return
	}
	now := s.boundNow(ctx)
	for i := range rows {
		held, until := approval.Hold(rows[i], now)
		rows[i].Held = held
		rows[i].HeldUntil = nil
		if held && !until.IsZero() {
			u := until
			rows[i].HeldUntil = &u
		}
	}
}

// projectEscalations sets EscalationTier/SLADueAt on every PENDING row from the notification outbox,
// in one batched read over the page. It describes notifications only, so a read failure or a backend
// without the capability leaves the fields unset rather than failing the list. Skipped when
// notifications are off, so rows left by an earlier config never show.
func (s *Server) projectEscalations(ctx context.Context, rows []types.ApprovalRequest) {
	rd, ok := s.cfg.Approvals.(store.ApprovalNotifyReader)
	if !ok || !notify.Enabled() {
		return
	}
	var ids []uuid.UUID
	for i := range rows {
		if rows[i].State == types.ApprovalPending {
			ids = append(ids, rows[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	esc, err := rd.ApprovalEscalations(ctx, ids, s.cfg.Now())
	if err != nil {
		slog.WarnContext(ctx, "approvals: escalation projection failed", slog.Any("error", err))
		return
	}
	for i := range rows {
		if e, ok := esc[rows[i].ID]; ok && rows[i].State == types.ApprovalPending {
			rows[i].EscalationTier, rows[i].SLADueAt = e.Tier, e.NextAt
		}
	}
}

// withHoldProjection and withHoldProjectionAll wrap handleListApprovals' own
// page/fetch-all closures so every PENDING row they return carries
// Held/HeldUntil (and the escalation fields) before servePage serializes it — the ONE projection point
// for every public GET /approvals read (handleListApprovals's four
// pageFn/allFn call sites, approvals.go). A nil pageFn (no DB-paged
// capability on this backend) stays nil, matching servePage's own fallback.
func (s *Server) withHoldProjection(r *http.Request, fn func(store.Page) ([]types.ApprovalRequest, error)) func(store.Page) ([]types.ApprovalRequest, error) {
	if fn == nil {
		return nil
	}
	return func(p store.Page) ([]types.ApprovalRequest, error) {
		rows, err := fn(p)
		if err != nil {
			return nil, err
		}
		s.projectHolds(r.Context(), rows)
		s.projectEscalations(r.Context(), rows)
		s.projectDecidable(r, rows)
		s.projectWallsBlock(r.Context(), rows)
		s.projectTakeoverSurface(r.Context(), rows)
		projectCallText(rows)
		return rows, nil
	}
}

func (s *Server) withHoldProjectionAll(r *http.Request, fn func() ([]types.ApprovalRequest, error)) func() ([]types.ApprovalRequest, error) {
	return func() ([]types.ApprovalRequest, error) {
		rows, err := fn()
		if err != nil {
			return nil, err
		}
		s.projectHolds(r.Context(), rows)
		s.projectEscalations(r.Context(), rows)
		s.projectDecidable(r, rows)
		s.projectWallsBlock(r.Context(), rows)
		s.projectTakeoverSurface(r.Context(), rows)
		projectCallText(rows)
		return rows, nil
	}
}

// projectDecidable sets Decidable on every PENDING row to the part of mayDecide's verdict the console can act on
// before a click: kind, ownership and, for a member's egress_domain row, the egress_host grant (#2604). The
// four-eyes switch is left out on purpose: it refuses with its own stated reason on the click, and a button
// disabled with no reason would be worse. The run is loaded (once per run) only for a non-operator, or when a
// unit has a deciders rule. A run that cannot be read, and for a non-operator deciders that cannot be read, leave
// the row's Decidable nil, which the console reads as "not told", never as "no". Deciders lists who decides a row
// a rule governs (deciders_resolve.go), and stays nil on every other row.
func (s *Server) projectDecidable(r *http.Request, rows []types.ApprovalRequest) {
	r = withDeciderMemo(r)
	operator := s.isSecurityOperator(r.Context())
	tree, terr := s.deciderTree(r.Context())
	needRun := !operator || tree != nil || terr != nil
	runs := map[uuid.UUID]*types.AgentRun{}
	for i := range rows {
		ap := rows[i]
		if ap.State != types.ApprovalPending {
			continue
		}
		var run types.AgentRun
		runUnread := false
		if needRun {
			got := s.projectedRun(r.Context(), runs, ap.RunID)
			if got == nil && !operator {
				if rows[i].RulesUnreadable = deciderKindOf(ap) != "" && (tree != nil || terr != nil); rows[i].RulesUnreadable {
					rows[i].SecondHuman = true // as for a security caller: the fallback rule asks for a second person
				}
				continue
			}
			if got != nil {
				run = *got
			} else {
				runUnread = true
			}
		}
		if !operator && terr != nil && deciderKindOf(ap) != "" {
			// decide reads the global tree before it looks at the run's unit, so a run with no unit is refused too: the
			// row is told as unreadable and not actionable whatever the run says.
			rows[i].RulesUnreadable, rows[i].SecondHuman = true, true
			continue
		}
		s.projectDecidableRow(r, decidableRead{operator: operator, tree: tree, terr: terr}, ap, &rows[i], run, runUnread)
	}
}

// projectedRun is the run behind one projected row, read once per run id into runs; nil when it cannot be read.
func (s *Server) projectedRun(ctx context.Context, runs map[uuid.UUID]*types.AgentRun, id uuid.UUID) *types.AgentRun {
	got, seen := runs[id]
	if !seen && s.cfg.Store != nil {
		if loaded, err := s.cfg.Store.GetRun(ctx, id); err == nil {
			got = &loaded
		}
		runs[id] = got
	}
	return got
}

// decidableRead is what projectDecidable reads once for the whole page: the caller's tier and the deciders tree
// with the error from reading it.
type decidableRead struct {
	operator bool
	tree     *deciderTree
	terr     error
}

// projectDecidableRow sets the verdict fields of one pending row: ap is the row as read, row the one written, and
// runUnread says the run behind it could not be read.
func (s *Server) projectDecidableRow(r *http.Request, rd decidableRead, ap types.ApprovalRequest, row *types.ApprovalRequest, run types.AgentRun, runUnread bool) {
	operator, tree, terr := rd.operator, rd.tree, rd.terr
	v, err := s.governingRule(r.Context(), ap, run)
	if err != nil && !operator {
		row.RulesUnreadable, row.SecondHuman = true, true // governingRule fails only for a kind a rule could govern
		return
	}
	may := ap.Kind != types.ApprovalCredentialReauth && !ap.PolicyChanged && s.decidableKindAndOwner(r, ap, run)
	row.Deciders = v.deciderList()
	// The cap decide enforces, so the console offers only scopes it accepts: a security caller whose rules or run
	// cannot be read decides once at most (deciderForDecide).
	unreadable := v.kind != "" && (err != nil || terr != nil || runUnread && tree != nil)
	row.RulesUnreadable = unreadable // deciderForDecide's fallback: the narrowest rule for a security caller
	if operator && unreadable {
		v.unreadable = true
	}
	row.SecondHuman = v.secondHuman() || unreadable // the rules that cannot be read are read as asking for a second person
	var scopeCap types.ApprovalScope
	if v.kind == types.DeciderKindEgressDomain {
		widest, ok := decisionScope(ap, v)
		if !ok {
			may = false // no scope this kind takes is one the cap lets through, whichever verb: nothing to offer
		}
		if v.effectiveMaxScope() != "" || hostCallExact(ap) {
			scopeCap = widest
		}
	} else if v.effectiveMaxScope() != "" {
		scopeCap, _ = decisionScope(ap, v) // no scope leaves a decision sent without one, which every such kind takes
	}
	if runUnread && unreadable && operator && !isAdminTokenCaller(r) {
		// A second person cannot be verified without the run, so decide refuses a security caller (503), the
		// admin token's break-glass aside; the row reads as the unreadable rules it is, and offers nothing.
		scopeCap, may = "", false
	}
	row.MaxScope = scopeCap
	row.Decidable = &may
}

// mayDecide reports whether the caller may ACT on ap (approve or at least deny it) WITHOUT loading either row again (both are in hand from the attention
// projection's own read) and WITHOUT writing a response. It mirrors decide()'s own gates, in the same order, restricted to the gates that depend only on
// WHO is asking and WHAT the row is, never on the request BODY (decide's scope rules 1-7 all read the POST body, which mayDecide has none of; a bodyless
// decide is what every attention-driven Approve/Deny button sends).
//
// One known divergence: an Azure DevOps escalation outside the administrator's ceiling. decide()'s ADO rule (adoDecisionRule,
// injection_ado_capability.go) refuses an APPROVE above the ceiling with a 403 before Decide() is reached, but mayDecide does not repeat that check, so
// a member sees "you" on a row they could still deny (deny is never ceiling-gated), just not approve. That is why the claim is "act (approve or at least
// deny)", not "approve would succeed".
//
// Pinned by TestMayDecideAgreesWithDecide, which drives the SAME cases through a real POST .../approve and asserts the two never disagree over that
// verb: a hand-matched mirror of authorizeUserDecision/requireSecondHuman is not enough, since decide() can grow a gate neither names.
func (s *Server) mayDecide(r *http.Request, ap types.ApprovalRequest, run types.AgentRun) bool {
	// decide()'s rule 3b: nobody decides a credential_reauth, security
	// operator included — 409 on every tier, unconditionally.
	if ap.Kind == types.ApprovalCredentialReauth {
		return false
	}
	// A row raised under a policy that is no longer in force is closed by a decision, never decided.
	if ap.PolicyChanged {
		return false
	}
	if s.helperBlocksDecision(r, ap.RunID, ap.RequestedAt) { // decide()'s support_helper_decision refusal
		return false
	}
	if !s.decidableKindAndOwner(r, ap, run) {
		return false
	}
	if !s.scopeAvailable(r, ap, run) {
		return false
	}
	return s.secondHumanAllows(r, ap, run)
}

// decisionScope is the widest scope a decision on a request may take, and whether any scope is open at all:
// the scopes its kind takes, cut by the cap that governs it (deciderVerdict.effectiveMaxScope). A plain egress
// request takes once, until and run; a host hold from a proxy that accepts once takes once and run; one from an
// older proxy takes run; one approved by its exact bytes takes once (hostCallDecisionRule). Under a cap below run
// an older proxy's hold is open to no decision, approve or deny. An Azure DevOps escalation takes once and run, an
// MCP call, a kubectl write and a download once. A credential takes run, or its single mint, named once here though
// it is sent with no scope. A held push takes none. It is the one rule the projection, the Waiting on
// you list and the attention view share.
func decisionScope(ap types.ApprovalRequest, v deciderVerdict) (types.ApprovalScope, bool) {
	var supported []types.ApprovalScope
	switch {
	case hostCallExact(ap):
		supported = []types.ApprovalScope{types.ScopeOnce}
	case hostCallAcceptsOnce(ap):
		supported = []types.ApprovalScope{types.ScopeOnce, types.ScopeRun}
	case isHostCallRow(ap):
		supported = []types.ApprovalScope{types.ScopeRun}
	case ap.Kind == types.ApprovalPushContent:
	case isMCPCallRow(ap), isKubeCallRow(ap), ap.Kind == types.ApprovalFileDownload:
		supported = []types.ApprovalScope{types.ScopeOnce}
	case ap.Kind != types.ApprovalEgressDomain: // an Azure DevOps escalation or a credential
		supported = []types.ApprovalScope{types.ScopeOnce, types.ScopeRun}
	default:
		supported = []types.ApprovalScope{types.ScopeOnce, types.ScopeUntil, types.ScopeRun}
	}
	limit := scopeRank(types.ScopeAlways) // no rule, no cap
	if c := v.effectiveMaxScope(); c != "" {
		limit = scopeRank(c)
	}
	var widest types.ApprovalScope
	for _, sc := range supported {
		if scopeRank(sc) <= limit && scopeRank(sc) > scopeRank(widest) {
			widest = sc
		}
	}
	return widest, widest != ""
}

// scopeAvailable reports whether a decision on ap has a scope to take under the cap that governs it. Only a host
// hold from an older proxy can have none; any other row takes once at least, and the rules are not read for it.
func (s *Server) scopeAvailable(r *http.Request, ap types.ApprovalRequest, run types.AgentRun) bool {
	if !isHostCallRow(ap) || hostCallExact(ap) || hostCallAcceptsOnce(ap) {
		return true
	}
	// decide reads the global tree before it looks at the run's unit, so a run with no unit meets the fallback too.
	_, terr := s.deciderTree(r.Context())
	v, err := s.governingRule(r.Context(), ap, run)
	v.unreadable = err != nil || terr != nil // rules that cannot be read cap a decision at once
	_, ok := decisionScope(ap, v)
	return ok
}

// decidableKindAndOwner mirrors authorizeUserDecision's verdict (the 404/403 gates), given ap/run already in hand: a security
// operator decides any kind (isSecurityOperator); otherwise only an egress_domain approval or a structural Azure DevOps escalation
// (adoEscalationScope) or MCP call (isMCPCallRow) on a run the caller owns (ownsRunOrAdmin) is decidable, and for an
// egress decision (isEgressDecision) only the caller must also hold the row's own host as an egress_host capability grant (capSeamAllowed). An ADO
// escalation needs no capability check here: ownership is authorizeUserDecision's whole member rule for that shape.
//
// Known gap, NOT reproduced here on purpose: decide()'s ADO rule (adoDecisionRule, injection_ado_capability.go) refuses an APPROVE
// above the administrator's ceiling with a 403 before Decide() runs, and this function says nothing about the ceiling. See
// mayDecide's doc for why that weaker claim is acceptable (the row can still be denied).
func (s *Server) decidableKindAndOwner(r *http.Request, ap types.ApprovalRequest, run types.AgentRun) bool {
	if s.isSecurityOperator(r.Context()) {
		return true
	}
	// Under a unit deciders rule the resolver is the whole verdict, as it is for authorizeUserDecision's member
	// arm; a rule that cannot be read refuses, as the decision does.
	if v, err := s.resolveDecider(r, ap, run); err != nil || v.rule != nil {
		return err == nil && v.decides()
	}
	_, isADO := adoEscalationScope(ap)
	isMCP := isExactCallRow(ap) // an MCP call or a held kubectl write
	if ap.Kind != types.ApprovalEgressDomain && !isADO && !isMCP {
		return false
	}
	if !s.ownsRunOrAdmin(r, run) {
		return false
	}
	if isADO || (isMCP && !isHostCallRow(ap)) {
		return true
	}
	allowed, err := s.capSeamAllowed(r.Context(), capEgressHost, approvalHost(ap))
	return err == nil && allowed
}

// secondHumanAllows mirrors requireSecondHuman's verdict, given ap/run
// already in hand (no re-fetch, no response write): only the kinds
// secondHumanGate maps to a switch are governed, each off by default, the
// admin-token break-glass always passes, LocalMode can never satisfy it (both operands
// of "a second human decided" are client-supplied there — see
// requireSecondHuman's own doc), and otherwise it refuses only when the
// asking principal IS the run's own creator, or sponsors the service identity that created it.
func (s *Server) secondHumanAllows(r *http.Request, ap types.ApprovalRequest, run types.AgentRun) bool {
	// A rule that cannot be read refuses a member in decidableKindAndOwner; a security caller then needs a second
	// person, as deciderForDecide requires of a kind a rule can name.
	r = withDeciderMemo(r) // one read answers both the rule and whether it could be read
	v, _ := s.governingRule(r.Context(), ap, run)
	if deciderKindOf(ap) != "" {
		_, terr := s.deciderTree(r.Context())
		v.unreadable = terr != nil
	}
	if _, on := secondHumanGateUnder(ap, v); !on {
		return true
	}
	if _, isPolicy := policyDeciderFrom(r.Context()); isPolicy {
		return false // requireSecondHuman's policy arm: an approval rule is never a second human
	}
	actorType, principal := actorFromRequest(r)
	if actorType == types.ActorSystem && principal == adminTokenPrincipal {
		return true // the same break-glass requireSecondHuman reports (and decide() then audits)
	}
	if s.cfg.LocalMode {
		return false // requireSecondHuman's unconditional 503: unenforceable here
	}
	authored, err := s.runAuthoredBy(r.Context(), run, principal)
	if err != nil || authored || askedForDownload(ap, principal) {
		return false
	}
	if same, err := s.runAuthorSharesEmail(r.Context(), run, oidcEmailFromContext(r.Context())); err != nil || same {
		return false
	}
	return !s.helperBlocksDecision(r, ap.RunID, time.Time{}) // requireSecondHumanUnder: a helper is never the second human
}
