// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// decisionRequest is the approve/deny body.
type decisionRequest struct {
	Reason string `json:"reason"`
	// Scope/ExpiresAt are named decision_* on the wire deliberately, not for
	// symmetry with the stored column. A bare "scope" collides with the
	// approval's own RequestedScope — the host JSON that is part of the PENDING
	// dedup index, and the identifier the console already binds to on three
	// surfaces — so a client would POST one name and read back another. A bare
	// "expires_at" collides with this table's OTHER expiry concept: the EXPIRED
	// state and approval.ExpireStale, which age out stale PENDING requests
	// rather than bounding a grant somebody actually made.
	//
	// Both are omitempty, so every pre-scope client (SDK, console, the bodyless
	// shell callers) puts nothing on the wire and Normalize() keeps `run`.
	Scope     types.ApprovalScope `json:"decision_scope,omitempty"`
	ExpiresAt *time.Time          `json:"decision_expires_at,omitempty"`
}

// maxDecisionUntil bounds an `until`-scoped grant. A decision that outlives
// every plausible run is an `always` in disguise — without always's
// operator-only gate, its durable workspace row, or the revocation PUT that
// makes it undoable — so the write boundary refuses to record one.
const maxDecisionUntil = 30 * 24 * time.Hour

// handleListApprovals returns approvals filtered by ?state= (empty = all) and
// ?run_id= (empty = every run), paginated by ?limit=&offset= (see parseListPage).
// Paging is DB-side when the lister implements the OPTIONAL approvalPageLister;
// decided rows are never deleted, so an unpaged read grows with deployment age.
// ?run_id= has its OWN reader (store.ApprovalsByRunPager), since the fetch-all path
// (Approvals.List, empty Page, no LIMIT) would read every row. A lister without
// these keeps servePage's fetch-all fallback and must filter INSIDE the closure,
// BEFORE servePage windows it: the list is requested_at DESC capped at maxListLimit,
// so filtering after would hide a run older than the newest 1000 approvals. A
// member's ?run_id= must name an owned run (getRunForInspectOrStop; a foreign or
// unknown id gets the byte-identical 404), and their UNSCOPED list is narrowed to
// runs they created (store.ApprovalsByRunCreatorPager), failing CLOSED without it.
func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	if s.listDecidableByMe(w, r) {
		return
	}
	state := types.ApprovalState(r.URL.Query().Get("state"))
	switch state {
	case "", types.ApprovalPending, types.ApprovalApproved, types.ApprovalDenied, types.ApprovalExpired,
		types.ApprovalCancelled:
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidApprovalState, "invalid state filter")
		return
	}
	var runID uuid.UUID
	if raw := r.URL.Query().Get("run_id"); raw != "" {
		var err error
		if runID, err = uuid.Parse(raw); err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRunIDParam, "invalid run_id")
			return
		}
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	scopeToOwner, ok := s.approvalsViewScope(w, r) // #1197: opt-in ?view=user forces this for every caller
	if !ok {
		return
	}

	if scopeToOwner { // security tier sees the org-wide queue (http.go's isSecurityOperator), unless view=user forced it
		if runID == uuid.Nil {
			pager, capable := s.cfg.Approvals.(store.ApprovalsByRunCreatorPager)
			if !capable {
				writeErrorReason(w, http.StatusInternalServerError, reasonListingUnscopedBackend, "approval listing is not scoped for members on this backend")
				return
			}
			principal := principalFromRequest(r)
			servePage(w, r, page, s.withHoldProjection(r, func(p store.Page) ([]types.ApprovalRequest, error) {
				return pager.ListApprovalsPageByRunCreator(r.Context(), principal, state, p)
			}), nil)
			return
		}
		// ?run_id= given: prove ownership up front, unless view=user names another person's run. Once proven, the
		// fetch-all + filter-by-runID path below is exactly as scoped as the admin path — it can only ever surface
		// THIS one, now-owned run's approvals.
		run, ok := s.getRunForInspectOrStop(w, r, runID)
		if !ok {
			return
		}
		// view=user is the caller's own runs, with run_id as without it: another person's run lists nothing.
		if r.URL.Query().Get("view") == "user" && !s.ownsRun(r, run) {
			servePage(w, r, page, nil, func() ([]types.ApprovalRequest, error) { return []types.ApprovalRequest{}, nil })
			return
		}
	}

	var pageFn func(store.Page) ([]types.ApprovalRequest, error)
	switch {
	case runID != uuid.Nil:
		// Run-scoped: filter at the DB. Fail-SAFE (not fail-closed): a backend
		// without the capability falls through to the fetch-all closure below,
		// which returns the identical rows. Ownership was already proven above.
		if pager, capable := s.cfg.Approvals.(store.ApprovalsByRunPager); capable {
			pageFn = s.withHoldProjection(r, func(p store.Page) ([]types.ApprovalRequest, error) {
				return pager.ListApprovalsPageByRun(r.Context(), runID, state, p)
			})
		}
	default:
		if pl, ok := s.cfg.Approvals.(approvalPageLister); ok {
			pageFn = s.withHoldProjection(r, func(p store.Page) ([]types.ApprovalRequest, error) {
				return pl.ListApprovalsPage(r.Context(), state, p)
			})
		}
	}
	servePage(w, r, page, pageFn, s.withHoldProjectionAll(r, func() ([]types.ApprovalRequest, error) {
		all, err := s.cfg.Approvals.List(r.Context(), state)
		if err != nil || runID == uuid.Nil {
			return all, err
		}
		out := make([]types.ApprovalRequest, 0, len(all))
		for _, ap := range all {
			if ap.RunID == runID {
				out = append(out, ap)
			}
		}
		return out, nil
	}))
}

// approvalPageLister is the optional DB-paged read surface an ApprovalService
// may additionally implement (see handleListApprovals). Deliberately NOT part
// of ApprovalService: test doubles embedding the interface keep compiling, the
// exact rationale store.Pager documents.
type approvalPageLister interface {
	ListApprovalsPage(ctx context.Context, state types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error)
}

// handleApproveApproval transitions an approval to APPROVED. For credential
// approvals the broker mints inside the same transaction that observes the
// APPROVED state (handled by the broker on the next mint call); here we only
// record the human decision via the approval FSM. Owner-or-admin FOR
// egress_domain approvals ONLY: see decide().
func (s *Server) handleApproveApproval(w http.ResponseWriter, r *http.Request) {
	s.decide(w, r, true)
}

// handleDenyApproval transitions an approval to DENIED (fail closed).
// Owner-or-admin for egress_domain approvals only: see decide().
func (s *Server) handleDenyApproval(w http.ResponseWriter, r *http.Request) {
	s.decide(w, r, false)
}

// decide is the ONE chokepoint both verbs funnel through; its ORDER is the
// correctness argument: (1) parse the id and decode the body, which depends on no
// row; (2) the MEMBER GATE, unconditional; (3) the scope rules, which read the
// approval / run / workspace; (4) the optional second-human gate (rule 8,
// requireSecondHuman); (5) Decide(), then the durable `always` write-back. Step 2
// must stay ahead of step 3: rule 4 (a scope on a non-egress_domain kind -> 400)
// before the ownership check would let a member tell a credential approval on
// someone else's run (400) from no such approval (404), the existence oracle
// authorizeUserDecision closes and docs/OPERATIONS.md states as policy.
// The one sentence a decision on an already-ended run gets back, worded like the
// console's CANCELLED_BODY (ui/.../copy.ts) and the git helper's cancelled-credential
// error. It is a 409, not a 404: the approval exists and the caller may see it.
const approvalRunEndedBody = "The run ended before anyone decided this; the approval has been cancelled and nothing was approved or denied"

// approvalRunPastLifetimeBody is the 409 body when the run has reached its lifetime cap: the lease sweep
// is about to end it and cancel the row, so nothing is decided in between.
const approvalRunPastLifetimeBody = "This run has reached its lifetime cap and is being ended; the request can no longer be decided"

// approvalRunStateUnreadableBody is the 503 body of an approve whose run could not be read.
const approvalRunStateUnreadableBody = "This approval's run could not be read to check that it is still going, so nothing was decided. Try again."

// refuseIfRunEnded is decide()'s last pre-Decide() rule. The terminal cascade
// (cancelRunApprovals) is supposed to have moved a dead run's rows to
// CANCELLED already, but that cascade is best-effort — a failed CancelForRun
// is logged and audited, never retried — and the three terminal writers all
// race a decision that is already in flight. A stranded PENDING row that
// reached Decide() would be decided for real: an `always` approve replays
// into the workspace allowlist (approvals_reconcile.go) on behalf of a
// sandbox that is gone, which is exactly the widening CANCELLED exists to
// stop. So CAS-cancel it here and answer 409, rather than a question whose
// asker no longer exists. decide has loaded the approval by here; the run is read
// only when the member gate had not. An approve whose run cannot be read is refused (503 run_unreadable), since
// neither rule below can be checked; a deny hands out nothing and goes on, and so does a run the store does not
// hold. A non-empty answer is the bypass-failure class: the response is written.
func (s *Server) refuseIfRunEnded(
	w http.ResponseWriter, r *http.Request,
	ap types.ApprovalRequest, run types.AgentRun, haveRun, approve bool,
) string {
	if !haveRun && ap.RunID != uuid.Nil && s.cfg.Store != nil {
		got, err := s.cfg.Store.GetRun(r.Context(), ap.RunID)
		switch {
		case err == nil:
			run, haveRun = got, true
		case approve && !errors.Is(err, store.ErrNotFound):
			slog.ErrorContext(r.Context(), "api: read an approval's run", "approval_id", ap.ID, "err", err)
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunUnreadable, approvalRunStateUnreadableBody)
			return reasonRunUnreadable
		}
	}
	// A row still waiting, or cancelled by the run's own end, answers run_ended. A decided or expired
	// row falls through to Decide, whose already_decided answer is the true one. (An empty state is a
	// row no store writes; treated as open.)
	if haveRun && isTerminalRunState(run.State) && (ap.State == "" || ap.State == types.ApprovalPending || ap.State == types.ApprovalCancelled) {
		if d, isPolicy := policyDeciderFrom(r.Context()); !isPolicy || !d.report { // a rule's report-only dry run moves no row
			s.cancelRunApprovals(r.Context(), ap.RunID)
		}
		writeErrorReason(w, http.StatusConflict, reasonApprovalRunEnded, approvalRunEndedBody)
		return "run_ended"
	}
	// A run at its lifetime cap is being ended by the lease sweep, whose kill cancels this row. It is not
	// decided in between: an approve now would hand a credential or a host to a run that is over.
	if haveRun && run.LifetimeCapAt != nil && (ap.State == "" || ap.State == types.ApprovalPending) {
		now, err := s.dbNow(r.Context()) // lifetime_cap_at is the database's stamp
		if err != nil {
			writeServerError(w, r, "read the database's clock", err)
			return "clock_unreadable" // nothing is decided; the person can retry
		}
		if pastLifetimeCap(run, now) {
			writeErrorReason(w, http.StatusConflict, reasonApprovalRunPastLifetime, approvalRunPastLifetimeBody)
			return "run_past_lifetime"
		}
	}
	return ""
}

// decisionScopeFitsKind refuses a decision_scope on a kind that takes none: only an egress_domain approval takes one,
// and a credential approval takes "run" (a per-run lease). An Azure DevOps escalation has its own rule (adoDecisionRule).
func decisionScopeFitsKind(w http.ResponseWriter, kind types.ApprovalKind, scope types.ApprovalScope) bool {
	if scope == "" || kind == types.ApprovalEgressDomain || (kind == types.ApprovalCredential && scope == types.ScopeRun) {
		return true
	}
	writeErrorReason(w, http.StatusBadRequest, reasonDecisionScopeInvalidForKind,
		"decision_scope is only valid on an egress_domain approval (or \"run\" on a credential approval, for a per-run lease)")
	return false
}

// recordBypassFailure writes the break-glass failure row when the admin token spent the four-eyes
// bypass (switch is non-empty) on a decision that then was not made; class says why.
func (s *Server) recordBypassFailure(r *http.Request, id uuid.UUID, ap types.ApprovalRequest, haveAP bool, bypassSwitch, class string) {
	if bypassSwitch == "" {
		return
	}
	decidedByType, decidedBy := actorFromRequest(r)
	s.recordAudit(r.Context(), s.auditEvent(bypassRunID(ap, haveAP), decidedByType, decidedBy,
		"approval.second_human.bypass", id.String(), "failure", mustJSON(map[string]any{
			"reason": "admin_token_break_glass", "switch": bypassSwitch, "error": class,
		})))
}

// writeDecideError answers a failed Decide. One sentinel: approval.ErrAlreadyDecided IS
// store.ErrAlreadyDecided.
func writeDecideError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, approval.ErrAlreadyDecided):
		writeErrorReason(w, http.StatusConflict, reasonApprovalAlreadyDecided, "approval already decided")
	case errors.Is(err, types.ErrApprovalPolicyChanged):
		writeErrorReason(w, http.StatusConflict, reasonApprovalPolicyChanged, approvalPolicyChangedBody)
	case errors.Is(err, types.ErrApprovalPolicyCurrent):
		writeErrorReason(w, http.StatusConflict, reasonApprovalPolicyCurrent, approvalPolicyCurrentBody)
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
	default:
		writeServerError(w, r, "decide approval", err)
	}
}

// refuseUndecidableKind is decide's rule 3b: a credential_reauth row, or a "Needs you" request
// (answered by taking over or declining, approvals_takeover.go, so an Approve cannot mark it taken
// with nobody holding control), answers 409 to every tier that can see it. True when it has answered.
func (s *Server) refuseUndecidableKind(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if err != nil {
		return false
	}
	var reason, body string
	switch ap.Kind {
	case types.ApprovalCredentialReauth:
		reason, body = reasonCredentialReauthNotDecidable, credentialReauthNotDecidableBody
	case types.ApprovalHumanTakeover:
		reason, body = reasonTakeoverNotDecidable, takeoverNotDecidableBody
	default:
		return false
	}
	if !s.canSeeApproval(r, ap) {
		return false
	}
	writeErrorReason(w, http.StatusConflict, reason, body)
	return true
}

// approvalResolved is what follows a request's move out of PENDING, after the write committed: the
// decision counted, and a run paused waiting on the request thawed. Every handler that decides or
// takes over a request ends in it, so no path leaves a run frozen on an answered request.
func (s *Server) approvalResolved(ctx context.Context, approved bool, runID uuid.UUID) {
	s.metrics.approvalDecided(approved)
	s.approvalClosed(ctx, runID)
}

// decisionScopeForKind is rule 4 for one approval. The kinds with a scope rule of their own settle the scope in
// this order; every other kind must fit decisionScopeFitsKind. It writes the refusal and reports false.
func (s *Server) decisionScopeForKind(w http.ResponseWriter, r *http.Request, ap types.ApprovalRequest,
	scope types.ApprovalScope, approve bool,
) (types.ApprovalScope, bool) {
	var isADO, isMCP, isFD, isKube, isHost, ok bool
	if scope, isADO, ok = s.adoDecisionRule(w, r, ap, scope, approve); !ok { // an Azure DevOps escalation
		return scope, false
	}
	if scope, isMCP, ok = mcpCallDecisionRule(w, ap, scope); !ok { // one MCP call is decided once (approvals_mcp_call.go)
		return scope, false
	}
	if scope, isFD, ok = fileDownloadDecisionRule(w, ap, scope); !ok { // a reviewed download is decided once (desktop_review.go)
		return scope, false
	}
	if scope, isKube, ok = kubeCallDecisionRule(w, ap, scope); !ok { // one kubectl write is decided once (approvals_kube_call.go)
		return scope, false
	}
	if scope, isHost, ok = hostCallDecisionRule(w, ap, scope); !ok { // a host rule hold is decided for the run, or once (approvals_host_call.go)
		return scope, false
	}
	if !mcpSandboxDecisionRule(w, ap, scope) { // an MCP server's hold is decided for the run at most (approvals_mcp_sandbox.go)
		return scope, false
	}
	if !isADO && !isMCP && !isKube && !isHost && !isFD && !decisionScopeFitsKind(w, ap.Kind, scope) {
		return scope, false
	}
	return scope, true
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := parseIDParam(w, r, "id", "approval")
	if !ok {
		return
	}
	closing := isCloseStale(r) // POST .../close-stale: every rule a deny runs, then a close, never a decision
	body, ok := decodeDecisionFor(w, r, closing)
	if !ok {
		return
	}

	// Loaded at most once each: the member gate needs both rows and the scope rules reuse
	// them; an OPERATOR's decide reads nothing before the scope-gated loads below, so the
	// default `run` scope and bodyless callers pay no new round trip. The gate loads
	// BOTH rows or NEITHER, so one flag seeds both; they diverge where rule 4 may load
	// the approval alone and leave the run for `always` to fetch.
	// Rule 3b, BEFORE the member gate but AFTER ownership: the contract is 409 on every
	// tier that can SEE the row, so a member who owned the run must not get the gate's
	// flat 404. The kind test must not move ahead of ownership: it would be an EXISTENCE
	// ORACLE (any member with a UUID could learn it was a credential_reauth approval of
	// somebody's run), so a foreign member still gets the byte-identical 404. It costs
	// one store read the scope rules need anyway.
	if s.refuseUndecidableKind(w, r, id) {
		return
	}
	r = withDeciderMemo(r) // the unit deciders are read once for this decision
	ap, run, loaded, ok := s.authorizeUserDecision(w, r, id)
	if !ok {
		return
	}
	haveAP, haveRun := loaded, loaded

	// --- Scope rules. ALL of them run before Decide(), because PENDING ->
	// decided is one-way: a rule that answered 4xx afterwards would be
	// rejecting a decision the operator can no longer take back.
	scope := body.Scope

	// Rules 1–3, which need no row at all (see validateDecisionScope).
	if !s.validateDecisionScope(w, r, scope, body.ExpiresAt) {
		return
	}

	// The store loads, gated on SCOPE. Rule 4 needs ap.Kind and can ONLY fire on the
	// operator path (the member gate already forced egress_domain or 404). Gating on
	// `always` alone would let an operator POSTing {"decision_scope":"once"} at a
	// CREDENTIAL approval get a 200 and a meaningless persisted scope, so gate on ANY
	// explicit scope, "run" included; only the bodyless/default "" path skips the load.
	// Unconditional, because credential_reauth is not decidable by anyone, so the
	// refusal cannot depend on the caller having sent a scope. It costs the operator's
	// bodyless Approve one store READ, the price of a rule that must hold on every path
	// into the one-way Decide().
	needAP := true
	if needAP && !haveAP {
		var err error
		if ap, err = s.cfg.Approvals.Get(r.Context(), id); err != nil {
			// The same answer the member gate gives for the same failed load,
			// and the same answer Decide() below gives for a row that vanished.
			writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
			return
		}
		haveAP = true
	}
	// Rule 3b, the BELT to the brace above: the same refusal after the loads, for the
	// row this path may have re-read. The early read is best-effort (a store blip there
	// must not turn a not-decidable kind into a decidable one), and readers look here.
	// A credential_reauth row is not a decision and is refused to every tier, security
	// operator included (409, not 403: the VERB does not apply). A Deny would change
	// nothing but the trail: the row resolves when its owner signs in, findPendingDup
	// matches PENDING only, and the sidecar's next resolve raises a FRESH PENDING row.
	// The console renders a door for this kind, not Approve/Deny; this is the
	// server-side half, so a hand-rolled POST cannot restore the pair.
	if ap.Kind == types.ApprovalCredentialReauth {
		writeErrorReason(w, http.StatusConflict, reasonCredentialReauthNotDecidable, credentialReauthNotDecidableBody)
		return
	}
	if ap.Kind == types.ApprovalHumanTakeover { // the belt to the early refusal above, for the same reason
		writeErrorReason(w, http.StatusConflict, reasonTakeoverNotDecidable, takeoverNotDecidableBody)
		return
	}
	if s.refuseHelperDecision(w, r, ap) { // a helper decides no hold raised from their request on
		return
	}
	// The Wardyn boundary bounds every decider's approve (boundary_meet.go), after the member gate so the
	// refusal is never an existence oracle.
	if approve && ap.Kind == types.ApprovalEgressDomain {
		// A restriction on the run's owner bounds it the same way (governance_restrictions.go).
		if run, haveRun, ok = s.admitApprovalBounds(w, r, ap, run, haveRun); !ok {
			return
		}
	}

	// Rule 4: a scope must MEAN something on the kind it is written to.
	// tool_call is bounded by the clamp, so no scope changes anything: refused.
	// credential is the same for once/until/always ("a credential mints exactly once by
	// construction"). `run` is the one exception, the whole of the per-run credential
	// lease (docs/adoption/corp-network-onboarding-findings.md): a git_pat installs a
	// STANDING credential helper git invokes on every operation, so single-use meant a
	// click per git op or standing auto-issue. A run-scoped decision is one approval,
	// re-mintable for this run's lifetime; the broker reads it RAW (leaseCoversRemint)
	// so no legacy decision becomes one. Deliberately NOT narrowed to git_pat here:
	// decide holds no grant and the broker enforces it where a lease is spent; a `run`
	// scope on another credential kind is recorded and leases nothing.
	if scope, ok = s.decisionScopeForKind(w, r, ap, scope, approve); !ok {
		return
	}
	// The unit deciders rule that governs this request, how this caller decides under it, and its max_scope
	// over the scope (deciders_resolve.go), then a unit or group decider's own egress_host grant (approval_authority.go).
	dv, scope, authorityHost, authorityAlert, ok := s.deciderForDecideWithAuthority(w, r, id, ap, &run, &haveRun, scope, approve)
	if !ok {
		return
	}
	if scope == "" && isHostCallRow(ap) { // a bodyless host rule hold no cap made once is decided for the run (hostCallDecisionRule)
		scope = types.ScopeRun
	}

	// target is the workspace an `always` decision persists to — resolved by
	// rules 5–7 (resolveAlwaysTarget), consumed by the write-back after Decide().
	var target uuid.UUID
	if scope == types.ScopeAlways {
		if target, ok = s.resolveAlwaysTarget(w, r, ap, run, haveRun, approve); !ok {
			return
		}
	}

	// Rule 8 — the optional SECOND-HUMAN gate on egress decisions. Last of the
	// pre-Decide() rules for the same reason they are all pre-Decide(): PENDING
	// -> decided is one-way. It loads what it needs (and nothing when the switch
	// is off), so a deployment that has not opted in pays no round trip.
	//
	// It REPORTS the admin-token break-glass rather than recording it: the row
	// carries the OUTCOME of the decision the bypass was spent on, and no
	// decision has been made yet at this line. Both emits are below Decide() —
	// success on the decided path, failure on the error path — so every bypass
	// leaves a row (docs/ENV.md's promise) and no row claims a decision that
	// did not happen (the repair that moved the emit down here).
	bypassSwitch, ok := s.requireSecondHumanUnder(w, r, id, ap, run, haveAP, haveRun, dv)
	if !ok {
		return
	}

	// Defence in depth: the run may have ENDED while this approval sat in
	// the queue (refuseIfRunEnded). Placed with the other pre-Decide() rules, and
	// for their reason: PENDING -> decided is one-way.
	if class := s.refuseIfRunEnded(w, r, ap, run, haveRun, approve); class != "" {
		// The admin token got past the four-eyes gate above before this refusal, so the break-glass
		// leaves its failure row here as it does when Decide fails (docs/ENV.md: every bypass writes one).
		s.recordBypassFailure(r, id, ap, haveAP, bypassSwitch, class)
		return
	}

	if s.policyDryRunStop(w, r, ap, scope) { // an approval rule's dry run stops here, before the one-way line
		return
	}
	decidedByType, decidedBy := actorFromRequest(r)

	if closing { // a close is no decision: it closes or answers here, and none of a decision's steps below runs
		s.closeStaleDecision(w, r, id, ap, haveAP, body.Reason, bypassSwitch)
		return
	}
	// approve -> State (decisionState) is the translation this line performs because ApprovalDecision.State is the
	// single source of truth DecideApproval persists (no separate bool to keep in sync).
	dctx, done := decisionContext(r.Context())
	defer done()
	r = r.WithContext(dctx) // what follows the write (its audit rows, resuming a paused run) is not cut either
	result, err := s.cfg.Approvals.Decide(dctx, id, decidedByType, types.ApprovalDecision{
		State:              decisionState(approve),
		DecidedBy:          decidedBy,
		Reason:             body.Reason,
		Scope:              scope,
		ExpiresAt:          body.ExpiresAt,
		Policy:             policyMatchFrom(r.Context()),
		Basis:              dv.basis,
		Rule:               dv.ruleRef(),
		DecidersUnreadable: dv.unreadable,
	})
	if err != nil {
		// The break-glass leaves a row even when the decision fails: it records that a
		// four-eyes rule was bypassed, and it was, at the gate above. docs/ENV.md promises
		// EVERY admin-token bypass writes one; an emit only on success would make the count
		// depend on whether the store answered.
		// The outcome must never claim a decision was made: "failure" plus the error class
		// says the gate was passed and the decision was not. The scope checks moved ABOVE
		// the break-glass branch still hold, so a failure row can only name an egress_domain
		// approval that exists.
		s.recordBypassFailure(r, id, ap, haveAP, bypassSwitch, decideErrorClass(err))
		writeDecideError(w, r, err)
		return
	}
	// Counted HERE, at the one service call both handlers (and every non-human
	// decision path) funnel through — never in handleApprove/handleDeny, which
	// would each need their own increment. The counter cannot live in
	// approval.Decide itself: internal/api imports internal/approval, so the
	// dependency only runs this way. A takeover request's decline decides through
	// Approvals.Decide too, and ends in the same approvalResolved.
	s.approvalResolved(r.Context(), approve, result.RunID)
	// The four-eyes break-glass on a decision that WAS made — the success half
	// of the pair, the failure half being the emit on Decide's error path
	// above. Recorded HERE and not inside the gate that detected it, so this
	// row can carry the outcome of the decision the bypass was spent on: only
	// this side of Decide() knows it happened, and only outcome="success"
	// honours the sentence docs/ENV.md, docs/OPERATIONS.md and the threat model
	// all use. Written from the gate's decision that the switch applied, so it
	// covers exactly the egress_domain approvals that exist and that the gate
	// would otherwise have blocked, and carrying the run id so the
	// actor_type=system approval.decide it sits beside is findable from it.
	if bypassSwitch != "" {
		s.recordAudit(r.Context(), s.auditEvent(&result.RunID, decidedByType, decidedBy,
			"approval.second_human.bypass", id.String(), "success", mustJSON(map[string]any{
				"reason": "admin_token_break_glass", "switch": bypassSwitch,
			})))
	}
	s.recordDeciderAuthorityAlert(r, result.RunID, id, dv, authorityHost, authorityAlert) // nothing unless an audit gap is owed one
	// The decision is already committed. Everything below is its DURABLE ECHO —
	// the permanent `always` grant on the workspace, the verify loop's
	// requirement row, and the fail-silent-BUT-AUDITED rows both of them write
	// when they give up. All of it ran on r.Context(), which net/http cancels the
	// instant the client socket goes: an operator who clicked Always and closed
	// the tab got a 200, a green console, no durable grant, and — because the
	// audit rows rode the same dead context — nothing anywhere saying so. The
	// boot-only heal in approvals_reconcile.go covers the egress half alone.
	//
	// One WithoutCancel for both callers, the idiom launchRecordRun (:486) and
	// the attach/ssh/ui lanes already use: keep the request's VALUES (principal,
	// trace ids, the ceiling memo) and drop only its cancellation.
	wbCtx := context.WithoutCancel(r.Context())
	if approve && !isMCPSandboxRow(result) {
		s.learnVerifyEgress(wbCtx, result, decidedByType, decidedBy)
	}
	// Outside the `if approve` above, which IS the approve-only guard: placing
	// this call beside learnVerifyEgress makes deny·always a silent no-op behind
	// a green UI — an operator's permanent deny that never reaches the workspace.
	//
	// The guard reads result.DecisionScope, i.e. what DecideApproval's RETURNING
	// echoed back, not the scope we sent: if the store's SET clause ever stops
	// persisting the column, this write-back stops firing too, and one
	// deny·always test catches BOTH failures instead of neither.
	if result.DecisionScope == types.ScopeAlways {
		s.persistWorkspaceEgressDecision(wbCtx, result, target, approve, decidedByType, decidedBy)
	}
	writeJSON(w, http.StatusOK, result)
}

// decodeDecisionRequest is decide's step 1: the body, and NOTHING that depends on a
// row. Its tolerances are delicate (three shipped clients depend on them).
// Decoded BY HAND on purpose; do NOT "unify" it with decodeStrict (helpers.go): that
// 400s EVERY decode error including io.EOF, but three shipped shell clients POST
// approve with no body and assert 200|202 (scripts/test-drive.sh x2,
// test/e2e/e2e.sh), and its DisallowUnknownFields would reject a field an older or
// newer client sends. A malformed or truncated body is a 400, not swallowed:
// truncation leaves Scope == "", which Normalize() reads as `run`, so a client
// meaning `once` would get a run-wide grant. io.ErrUnexpectedEOF catches it; only an
// empty body (io.EOF) is tolerated; a second value or a duplicate key is a 400 too.
// The reason is bounded here, before any row is read, and refused rather than
// truncated (a decided row keeps it forever), by maxGovernanceRejectReasonLen.
func decodeDecisionRequest(w http.ResponseWriter, r *http.Request) (decisionRequest, bool) {
	var body decisionRequest
	if r.Body == nil {
		return body, true
	}
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxDecisionBody), &body, false); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonRequestBodyTooLarge, "request body exceeds size limit")
			return body, false
		}
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "invalid request body")
		return body, false
	}
	if utf8.RuneCountInString(body.Reason) > maxGovernanceRejectReasonLen {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "reason: at most 512 characters")
		return body, false
	}
	return body, true
}

// maxDecisionBody caps an approve/deny body: readRejectReason's ceiling, room
// for a 512-character reason even fully \u-escaped plus the scope fields and
// any field a newer client adds.
const maxDecisionBody = 16 << 10
