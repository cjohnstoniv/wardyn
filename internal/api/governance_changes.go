// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The /governance/changes routes: list and read the changes held for a second human, and approve or
// reject one. Registered on securityOps; the per-target approver table (governanceChangeKinds)
// decides inside each handler who may act on which kind, so a kind that only a super admin may write
// is never shown to, or decided by, a security admin.
//
// A decision is ONE transaction (store.DecideGovernanceChange): lock the change row; require it
// pending and unexpired; re-check that the approver is still who they were (a revoked token, a
// session cut off, a role that no longer passes); compare the target and the deployment default with
// what the proposal reviewed (409 governance_change_stale on a mismatch); apply the write through the
// store's Querier forms; move the state; commit. The audit rows follow the commit. A failure anywhere
// before the commit leaves the target unwritten and the change pending.
package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// governanceChangeStates is the closed set a list may be narrowed to.
var governanceChangeStates = []string{
	types.GovernanceChangePending, types.GovernanceChangeApplied, types.GovernanceChangeRejected,
	types.GovernanceChangeExpired, types.GovernanceChangeStale,
}

// mountGovernanceChangeRoutes registers the seven /governance/changes routes on the unit-admin tier
// (governance.go): a unit admin lists, reads and decides the changes inside their units, and the
// per-change approver below decides which those are. The group a mount function receives is decided
// at the call site, and authz_test.go's chi.Walk matrix is what enforces it.
func (s *Server) mountGovernanceChangeRoutes(unit chi.Router) {
	unit.Get("/governance/changes", s.handleListGovernanceChanges)
	unit.Get("/governance/changes/{id}", s.handleGetGovernanceChange)
	unit.Get("/governance/changes/{id}/impact", s.handleGetGovernanceChangeImpact)
	unit.Post("/governance/changes/{id}/approve", s.handleApproveGovernanceChange)
	unit.Post("/governance/changes/{id}/reject", s.handleRejectGovernanceChange)
	unit.Put("/governance/changes/{id}/note", s.handlePutGovernanceChangeNote)
	unit.Delete("/governance/changes/{id}/approval", s.handleTakeBackGovernanceApproval)
}

// handleListGovernanceChanges lists changes newest first. ?state= narrows to one state and defaults to
// pending, the queue an approver works. ?approver=security narrows to the changes only a security admin
// may decide. A change of a kind the caller may not approve is not listed.
func (s *Server) handleListGovernanceChanges(w http.ResponseWriter, r *http.Request) {
	r = withDeciderMemo(r) // the deciders rules are read once for the whole queue, not once per change
	state := r.URL.Query().Get("state")
	if state == "" {
		state = types.GovernanceChangePending
	}
	if !slices.Contains(governanceChangeStates, state) {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernanceChangeStateInvalid,
			"state must be one of "+strings.Join(governanceChangeStates, ", "))
		return
	}
	approver := r.URL.Query().Get("approver")
	if approver != "" && approver != governanceApproverSecurity {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "approver must be "+governanceApproverSecurity)
		return
	}
	all, err := s.cfg.Store.ListGovernanceChanges(r.Context(), state)
	if err != nil {
		writeServerError(w, r, "list governance changes", err)
		return
	}
	// The pending queue is read whole, so the bound is applied to what this caller may see: an older
	// change they may decide is never hidden behind newer ones they may not. Any other state is read to
	// one row past MaxGovernanceChangeList, so a longer read means older changes may be hidden from this
	// caller. Either way a cut list says so (the header the other capped lists set), and a list of
	// exactly the bound is complete.
	truncated := false
	if state != types.GovernanceChangePending && len(all) > store.MaxGovernanceChangeList {
		all, truncated = all[:store.MaxGovernanceChangeList], true
	}
	out := make([]types.GovernanceChange, 0, min(len(all), store.MaxGovernanceChangeList))
	for _, ch := range all {
		if !s.canSeeGovernanceChange(r, ch) || (approver != "" && !s.securityOnlyChange(r, ch)) {
			continue
		}
		if len(out) == store.MaxGovernanceChangeList {
			truncated = true
			break
		}
		out = append(out, s.changeForRead(r, ch))
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	body, err := s.listWithApprovals(r, out)
	if err != nil {
		writeServerError(w, r, "list governance change approvals", err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// handleGetGovernanceChange returns one change with its diff. A change the caller may not approve
// answers 404, the hidden-404 parity the rest of the API keeps.
func (s *Server) handleGetGovernanceChange(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "governance change")
	if !ok {
		return
	}
	ch, err := s.cfg.Store.GetGovernanceChange(r.Context(), id)
	if err == nil && !s.canSeeGovernanceChange(r, ch) {
		err = store.ErrNotFound
	}
	if notFoundIf(w, err, "governance change", reasonGovernanceChangeNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "read governance change", err)
		return
	}
	s.writeChangeView(w, r, ch)
}

func (s *Server) handleApproveGovernanceChange(w http.ResponseWriter, r *http.Request) {
	s.decideGovernanceChange(w, r, true)
}

func (s *Server) handleRejectGovernanceChange(w http.ResponseWriter, r *http.Request) {
	s.decideGovernanceChange(w, r, false)
}

// govRefusal is a refusal decided inside the decision transaction, carried out of it so the
// transaction rolls back (the change stays pending) and the response is written after.
type govRefusal struct {
	write func(w http.ResponseWriter, r *http.Request)
	// why is a short label for the error text.
	why string
	// failure, when set, is the class an approval refused this way records on its failure row; an empty
	// failure records none.
	failure string
}

func (e *govRefusal) Error() string { return "governance change refused: " + e.why }

// readRejectReason reads the optional {reason} body of a reject: trimmed, at most 512 characters, and
// free of control characters. A reason that fails either is a 400 that leaves the change pending.
func (s *Server) readRejectReason(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, ok := readCappedBody(w, r, 16<<10, "request body")
	if !ok {
		return "", false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return "", true
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := types.DecodeOneJSON(bytes.NewReader(body), &req, true); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "invalid JSON body: "+err.Error())
		return "", false
	}
	reason := strings.TrimSpace(req.Reason)
	switch {
	case utf8.RuneCountInString(reason) > maxGovernanceRejectReasonLen:
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "reason: at most 512 characters")
		return "", false
	case !controlCharFree(reason):
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "reason: must not contain control characters")
		return "", false
	}
	return reason, true
}

// sameGovernanceHuman reports whether the approver is the person who proposed the change: the same
// principal, or the same non-empty email once case-folded. requireSecondHuman compares the principal
// only; here one person holding two principals (an SSO session and an API token, or two identity
// provider subjects with one mailbox) must not count as two humans. It is the conservative test and
// serves refusals only: an email that sign-in does not vouch for is reason enough to refuse a second
// approval, never evidence that the caller owns the change (ownsGovernanceChange decides that).
func sameGovernanceHuman(ch types.GovernanceChange, principal, email string) bool {
	if principal != "" && principal == ch.ProposedBy {
		return true
	}
	return email != "" && ch.ProposedByEmail != "" && strings.EqualFold(email, ch.ProposedByEmail)
}

// ownsGovernanceChange reports whether the caller holds the rights a proposer has over their own
// change: read it, write its note, withdraw it. That is the same principal (an SSO session and the API
// tokens it mints carry one), or the same non-empty email once case-folded only when sign-in vouches
// for every caller's email (emailTrusted). An email sign-in does not vouch for can be anyone's claim,
// so matching it would hand one principal's change to another, an admin of an unrelated unit included.
func (s *Server) ownsGovernanceChange(ch types.GovernanceChange, principal, email string) bool {
	if principal != "" && principal == ch.ProposedBy {
		return true
	}
	return s.emailTrusted() && email != "" && ch.ProposedByEmail != "" && strings.EqualFold(email, ch.ProposedByEmail)
}

// secondApproverSentence is the refusal of a proposer approving their own change. With the switch off a
// change is held because a unit admin's widening always is, so the sentence names no switch then.
func secondApproverSentence() string {
	const rule = "A second human must approve this — you proposed it, so someone else approves it (you may reject it)"
	if envEnabled(envGovernanceSecondHuman) {
		return envGovernanceSecondHuman + " is set: " + rule
	}
	return rule
}

// recheckApprover re-establishes, inside the decision transaction, that the approver still has the
// authority they had when the request was authenticated (the admin token is never re-checked). A
// session's identity is the one it authenticated with: its session is read again on q (recheckLiveSession),
// then its approver predicate is asked again with
// the unit scope read on q: a grant revoked, or a unit re-parented out of the approver's subtree,
// after the pre-check refuses. An API token's row is read again by id (revoked or expired is refused),
// its owner check is asked again as apiTokenAuth asks it (the credential cutoff and the identity row,
// not the browser-session cut), and the approver predicate is re-evaluated against the role the row
// holds now, its scope also read on q. Each failure is the auth lane's own answer, never a pass.
// A scoped approver's read is taken under the graph lock (after the change row, before any key
// lock), which a re-parent, a grant and a revoke also take: each commits before the read or after
// the decision, never between.
func (s *Server) recheckApprover(ctx context.Context, r *http.Request, q store.Querier, kind govKind) error {
	if kind.approver.scoped {
		if err := store.LockGovernanceGraph(ctx, q); err != nil {
			return err
		}
	}
	t, err := s.recheckLiveToken(ctx, q)
	if err != nil {
		return err
	}
	if t == nil {
		if tx := r.WithContext(withUnitScopeTx(ctx, q)); !kind.approver.allowed(s, tx) {
			return s.denyApproverOn(kind, tx)
		}
		return nil
	}
	// A cli_access token publishes the role user whatever the row holds, as apiTokenAuth clamps it.
	role := t.Role
	if t.Kind == types.APITokenKindCLIAccess {
		role = oidc.RoleUser
	}
	fresh := withUnitScopeTx(withHumanIdentity(ctx, t.Principal, t.Email, role, t.UserType, t.Groups, t.GroupsTruncated == nil || *t.GroupsTruncated), q)
	if tx := r.WithContext(fresh); !kind.approver.allowed(s, tx) {
		return s.denyApproverOn(kind, tx)
	}
	return nil
}

// recheckLiveToken re-reads a token caller's token on q: revoked or expired, a revoked session and a
// stale role stamp each refuse as the auth lane does. A session caller has no token: its session is read again on q
// instead (recheckLiveSession), and it gets nil and that answer. A
// proposer's withdraw takes this check too, so a token revoked after the request was authenticated
// cannot withdraw.
func (s *Server) recheckLiveToken(ctx context.Context, q store.Querier) (*types.APIToken, error) {
	tokenID := apiTokenIDFromContext(ctx)
	if tokenID == uuid.Nil {
		return nil, s.recheckLiveSession(ctx, q)
	}
	t, err := store.GetLiveAPITokenQ(ctx, q, tokenID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, &govRefusal{why: "approver token revoked or expired", write: func(w http.ResponseWriter, r *http.Request) {
			s.auditAuthFailed(r, "invalid_admin_token")
			writeErrorReason(w, http.StatusUnauthorized, reasonInvalidAdminToken, "invalid admin token")
		}}
	case err != nil:
		return nil, err
	}
	if s.cfg.SessionRevocations != nil {
		status, rerr := s.approverSessionStatus(ctx, q, t)
		if rerr != nil {
			return nil, &govRefusal{why: "session revocation unreadable", write: func(w http.ResponseWriter, r *http.Request) {
				s.metrics.authStoreErrorInc()
				writeErrorReason(w, http.StatusServiceUnavailable, reasonTokenLookupUnavailable, "api token lookup failed")
			}}
		}
		if status != oidc.SessionLive {
			return nil, &govRefusal{why: "approver session revoked", write: func(w http.ResponseWriter, r *http.Request) {
				s.auditAuthFailed(r, "invalid_admin_token")
				writeErrorReason(w, http.StatusUnauthorized, reasonInvalidAdminToken, "invalid admin token")
			}}
		}
	}
	if s.cfg.RoleStampTTL > 0 && !sshRoleFresh(t.IdentityStampedAt, s.cfg.Now().UTC(), s.cfg.RoleStampTTL) {
		return nil, &govRefusal{why: "approver role stamp stale", write: func(w http.ResponseWriter, r *http.Request) {
			s.refuseStaleRoleStamp(w, r, t)
		}}
	}
	return &t, nil
}

// recheckLiveSession re-reads, on q, the session that admitted a caller with no token, as oidc's Middleware reads
// it on that session's next request: signed out, revoked, turned off, or past the authority epoch it was issued
// under since the request was authenticated, it is refused with that request's answer and audited as an auth
// failure. A caller whose session carries no epoch is read at epoch -1. Nothing is read without a revocation store
// or without a person.
func (s *Server) recheckLiveSession(ctx context.Context, q store.Querier) error {
	principal := oidcHumanFromContext(ctx)
	if s.cfg.SessionRevocations == nil || principal == "" {
		return nil
	}
	epoch, ok := oidc.AuthorityEpochFromContext(ctx)
	if !ok {
		epoch = -1
	}
	issue := oidc.Issue{At: oidc.IssuedAtFromContext(ctx), Seq: oidc.RevocationSeqFor(ctx, principal)}
	status, err := s.sessionStatusAtEpoch(ctx, q, principal, oidcEmailFromContext(ctx), issue, epoch)
	code, reason, msg := http.StatusUnauthorized, "", ""
	switch {
	case err != nil:
		code, reason, msg = http.StatusServiceUnavailable, sessionRevocationUnavailable, sessionUnavailableMsg
	case status == oidc.SessionDeactivated:
		reason, msg = sessionDeactivated, sessionDeactivatedMsg
	case status != oidc.SessionLive:
		reason, msg = sessionRevoked, sessionRevokedMsg
	default:
		return nil
	}
	return &govRefusal{why: "approver session " + reason, write: func(w http.ResponseWriter, r *http.Request) {
		if reason == sessionRevocationUnavailable {
			s.metrics.authStoreErrorInc()
		}
		s.auditRejectedSession(r, reason)
		writeErrorReason(w, code, reason, msg)
	}}
}

// A database-backed revocation check must share the decision's connection.
func (s *Server) approverSessionStatus(ctx context.Context, q store.Querier, t types.APIToken) (oidc.SessionStatus, error) {
	return s.sessionStatusAt(ctx, q, t.Principal, t.Email, oidc.Issue{At: t.CreatedAt, Seq: t.RevSeq})
}

// sessionStatusAt is the identity-level (epoch -1) status of a credential issued at issue, read on q.
func (s *Server) sessionStatusAt(ctx context.Context, q store.Querier, principal, email string, issue oidc.Issue) (oidc.SessionStatus, error) {
	return s.sessionStatusAtEpoch(ctx, q, principal, email, issue, -1)
}

// sessionStatusAtEpoch is the status of a credential issued at issue, read on q, for a credential admitted under
// epoch. A session cookie's own epoch (0 or more) also counts the browser-session cuts and an identity row past
// that epoch, as the cookie's own check does; -1 is the identity-level status.
func (s *Server) sessionStatusAtEpoch(ctx context.Context, q store.Querier, principal, email string, issue oidc.Issue, epoch int64) (oidc.SessionStatus, error) {
	if rev, ok := s.cfg.SessionRevocations.(interface {
		SessionStatusQ(context.Context, store.Querier, string, string, oidc.Issue, int64) (oidc.SessionStatus, error)
	}); ok {
		return rev.SessionStatusQ(ctx, q, principal, email, issue, epoch)
	}
	return oidc.CheckSession(ctx, s.cfg.SessionRevocations, principal, email, issue, epoch)
}

// denyApprover is the refusal a caller whose tier does not pass the kind's approver predicate gets.
func (s *Server) denyApprover(kind govKind) *govRefusal {
	return &govRefusal{why: "approver tier", write: func(w http.ResponseWriter, r *http.Request) {
		kind := kind // this refusal's own copy: refusal may name the reason
		if kind.approver.refusal != nil {
			kind.approver.reason = kind.approver.refusal(s, r)
		}
		s.refuse(w, r, authz.Deny(kind.approver.reason, govChangeTarget, ""))
	}}
}

// denyApproverOn is denyApprover with the reason named on tx, the in-transaction request whose check
// refused: the outer request's per-request scope memo still holds the pre-check's answer, so naming
// the reason there would call a unit admin whose unit moved out a security-admin refusal.
func (s *Server) denyApproverOn(kind govKind, tx *http.Request) *govRefusal {
	if kind.approver.refusal != nil {
		kind.approver.reason = kind.approver.refusal(s, tx)
		kind.approver.refusal = nil
	}
	return s.denyApprover(kind)
}

// decideGovernanceChange is approve (apply the held write) and reject (apply nothing) in one body,
// since the two differ only in the apply and the distinct-human rule: the proposer may reject their
// own change, which applies nothing. That reject is a withdrawal, allowed to the proposer even outside
// the change's approvers; approving stays the approvers' alone.
func (s *Server) decideGovernanceChange(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := parseIDParam(w, r, "id", "governance change")
	if !ok {
		return
	}
	bypass := isAdminTokenCaller(r)
	if envEnabled(envGovernanceSecondHuman) && s.cfg.LocalMode && !bypass {
		s.refuseGovernanceLocalMode(w)
		return
	}
	var reason string
	if !approve {
		if reason, ok = s.readRejectReason(w, r); !ok {
			return
		}
	}
	ctx := r.Context()
	head, err := s.cfg.Store.GetGovernanceChange(ctx, id)
	if notFoundIf(w, err, "governance change", reasonGovernanceChangeNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "read governance change", err)
		return
	}
	kind, known := governanceChangeKinds[head.TargetKind]
	if !known {
		writeServerError(w, r, "decide governance change", errors.New("unknown target kind "+head.TargetKind))
		return
	}
	kind = kind.forChange(head)
	actorType, principal := actorFromRequest(r)
	email := oidcEmailFromContext(ctx)
	allowed := bypass || kind.approver.allowed(s, r)
	withdraw := !allowed && !approve && s.ownsGovernanceChange(head, principal, email)
	if !allowed && !withdraw {
		s.denyApprover(kind).write(w, r)
		return
	}
	if approve && head.TargetKind == govKindAssistantSettings && !s.assistantHoldDecidable(w, r) {
		return
	}
	ar, ok := s.approvalRunFor(w, r, head, approve, bypass, principal, email, reason)
	if !ok {
		return
	}
	var applied govApplied
	var out types.GovernanceChange
	if approve && head.TargetKind == govKindEgressListSource {
		// Its fetch runs before any lock, then each attempt plans, takes the site-config door lock and decides
		// (egress_list_held.go).
		if out, ok, err = s.decideListSourceApproval(w, r, id, head, kind, bypass, actorType, principal, email, ar, &applied); !ok {
			return
		}
	} else {
		if approve && (head.TargetKind == govKindUnit || head.TargetKind == govKindRestriction) {
			// The site-config lock before the decision transaction's graph lock, as writeGovernanceUnit
			// takes them: applyUnitChange reads governance_max_depth, and both applies read the site's image
			// signers, so a lowering or a signer removal (PUT /site-config holds this lock) cannot slip
			// between the read and the write.
			var unlock func()
			if r, unlock, ok = s.lockDoor(w, r, db.SiteConfigLockClass); !ok {
				return
			}
			defer unlock()
			ctx = r.Context()
		}
		decision := store.GovernanceDecision{To: types.GovernanceChangeApplied, By: principal, ByEmail: email}
		if !approve {
			decision.To, decision.Reason = types.GovernanceChangeRejected, reason
		}
		out, err = s.cfg.Store.DecideGovernanceChange(ctx, id, decision, s.decideInTx(ctx, r, kind, approve, bypass, withdraw, principal, email, ar, &applied))
	}
	if errors.Is(err, store.ErrGovernanceApprovalRecorded) {
		s.answerRecordedApproval(w, r, out, ar, actorType)
		return
	}
	if err != nil {
		s.answerFailedDecision(w, r, head, approve, bypass, actorType, principal, err)
		return
	}
	tokensNotRevoked, runsNotEnded, runsNamed := s.auditDecision(r, out, applied, approve, bypass, actorType, principal, email, reason)
	s.answerDecided(w, r, out, applied.action, tokensNotRevoked, runsNotEnded, runsNamed)
}

// answerDecided is a decided change's 200. An approved role-mapping change whose revocation failed says so, as the
// direct write does; so does an approved service identity suspension that could not end every live run. runsNamed is
// whether the target's row names the runs left (runs_left), which a removal's answer points to.
func (s *Server) answerDecided(w http.ResponseWriter, r *http.Request, out types.GovernanceChange, action string, tokensNotRevoked, runsNotEnded, runsNamed bool) {
	if !tokensNotRevoked && !runsNotEnded {
		writeJSON(w, http.StatusOK, s.changeForRead(r, out))
		return
	}
	detail := roleTokensNotReached
	if runsNotEnded {
		detail = serviceRunsNotEnded
		if action == "service_identity.sponsor.remove" {
			detail = serviceSponsorRemovalRunsNotEnded
			if !runsNamed {
				detail = serviceSponsorRemovalRunsUnread
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		types.GovernanceChange
		TokensRevocationFailed bool   `json:"tokens_revocation_failed,omitempty"`
		RunsEndFailed          bool   `json:"runs_end_failed,omitempty"`
		Detail                 string `json:"detail"`
	}{s.changeForRead(r, out), tokensNotRevoked, runsNotEnded, detail})
}

// decideInTx is the decision transaction's body: a proposer's withdraw re-reads their token and
// re-matches the proposer on the locked row and applies nothing; an approver decision re-checks the
// approver (and the distinct-human rule on approve) unless the admin token bypasses, then an approval
// applies the held write into *applied.
func (s *Server) decideInTx(ctx context.Context, r *http.Request, kind govKind, approve, bypass, withdraw bool,
	principal, email string, ar *approvalRun, applied *govApplied) store.GovernanceDecideFunc {
	return func(q store.Querier, ch types.GovernanceChange) error {
		if withdraw {
			if _, err := s.recheckLiveToken(ctx, q); err != nil {
				return err
			}
			if !s.ownsGovernanceChange(ch, principal, email) {
				return s.denyApprover(kind)
			}
			return nil
		}
		if !bypass {
			if err := s.recheckApprover(ctx, r, q, kind); err != nil {
				return err
			}
			if approve && sameGovernanceHuman(ch, principal, email) {
				return &govRefusal{why: "approver proposed the change", write: func(w http.ResponseWriter, r *http.Request) {
					s.refuse(w, r, authz.Deny(authz.ReasonSecondHumanRequired, govChangeTarget, secondApproverSentence()))
				}}
			}
		}
		if !approve {
			return nil
		}
		if ar != nil {
			return s.decideMulti(ctx, r, q, kind, ch, ar, applied)
		}
		var err error
		*applied, err = s.applyHeld(r, q, kind, ch)
		return err
	}
}

// auditDecision records a committed decision: an approval writes the target's own row, as a direct
// write would have, plus governance.change.approve (and the bypass row when the admin token spent
// one); a reject writes governance.change.reject, marked withdrawn when the proposer made it, and a
// request kind's own reject row after it. It reports whether the applied change's after-commit work
// failed to revoke the tokens it demoted (a role mapping's tokens_revocation_failed), and whether it failed to
// end a suspended service identity's live runs (runs_end_failed), and whether the row names the runs left
// (runs_left).
func (s *Server) auditDecision(r *http.Request, out types.GovernanceChange, applied govApplied, approve, bypass bool,
	actorType types.ActorType, principal, email, reason string) (tokensNotRevoked, runsNotEnded, runsNamed bool) {
	ctx := r.Context()
	data := map[string]any{"target_kind": out.TargetKind, "target_key": out.TargetKey, "proposed_by": out.ProposedBy}
	if approve {
		for k, v := range applied.approvalData {
			data[k] = v
		}
		// The target's own row, as a direct write would have written it, with the actor the approver
		// and the two facts that tie it to the proposal.
		tdata := map[string]any{}
		for k, v := range applied.data {
			tdata[k] = v
		}
		if applied.afterCommit != nil {
			for k, v := range applied.afterCommit() {
				tdata[k] = v
			}
		}
		tdata["change_id"], tdata["proposed_by"] = out.ID, out.ProposedBy
		if units, strict, scoped := unitChangeScope(out); scoped {
			// A change a unit admin may decide records who made it, in which scope it was approved, and by whom.
			tdata["actor"], tdata["approver"], tdata["unit_scope"] = out.ProposedBy, principal, s.auditUnitScope(ctx, units[0], strict)
		}
		tokensNotRevoked = tdata["tokens_revocation_failed"] == true
		runsNotEnded = tdata["runs_end_failed"] == true
		runsLeft, _ := tdata["runs_left"].([]string)
		runsNamed = len(runsLeft) > 0
		s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, applied.action, applied.target, "success", mustJSON(tdata)))
		s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, "governance.change.approve", out.ID.String(), "success", mustJSON(data)))
		if bypass {
			s.recordGovernanceBypass(r, out.TargetKind, out.ID.String(), "success", map[string]any{"change_id": out.ID, "proposed_by": out.ProposedBy})
		}
	} else {
		if reason != "" {
			data["reason"] = reason
		}
		withdrawn := s.ownsGovernanceChange(out, principal, email)
		if withdrawn {
			data["withdrawn"] = true // the proposer rejected their own change
		}
		s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, "governance.change.reject", out.ID.String(), "success", mustJSON(data)))
		if kind := governanceChangeKinds[out.TargetKind]; kind.rejectAction != "" {
			s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, kind.rejectAction, out.ID.String(), "success", mustJSON(s.requestRejectData(ctx, out, withdrawn))))
		}
	}
	return tokensNotRevoked, runsNotEnded, runsNamed
}

// answerFailedDecision writes the response for a decision that did not commit as asked, and the audit
// rows that record it: a lapsed change is moved to expired (governance.change.expire), and an approval
// that failed for a stale target, a change no longer pending, an error or a refusal that names a failure
// class is recorded as governance.change.approve with outcome failure and that class, beside a failed
// bypass row when the admin token spent one.
func (s *Server) answerFailedDecision(w http.ResponseWriter, r *http.Request, head types.GovernanceChange, approve, bypass bool,
	actorType types.ActorType, principal string, err error) {
	ctx := r.Context()
	failed := func(class string) {
		if !approve {
			return
		}
		data := map[string]any{"target_kind": head.TargetKind, "target_key": head.TargetKey, "proposed_by": head.ProposedBy, "error": class}
		s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, "governance.change.approve", head.ID.String(), "failure", mustJSON(data)))
		if bypass {
			s.recordGovernanceBypass(r, head.TargetKind, head.ID.String(), "failure", map[string]any{"change_id": head.ID, "error": class})
		}
	}
	var refusal *govRefusal
	var notPending *store.ErrGovernanceChangeNotPending
	var write *unitWriteError
	switch {
	case errors.As(err, &refusal):
		if refusal.failure != "" {
			failed(refusal.failure)
		}
		refusal.write(w, r)
	case errors.As(err, &notPending):
		if notPending.Lapsed {
			s.recordAudit(ctx, s.auditEvent(nil, actorType, principal, "governance.change.expire", head.ID.String(), "success",
				mustJSON(map[string]any{"target_kind": head.TargetKind, "target_key": head.TargetKey})))
		}
		failed("not_pending")
		writeErrorReason(w, http.StatusConflict, reasonGovernanceChangeNotPending,
			"this change is no longer pending ("+notPending.State+")")
	case errors.Is(err, store.ErrGovernanceChangeStale):
		failed("stale")
		writeErrorReason(w, http.StatusConflict, reasonGovernanceChangeStale,
			"the target, or the deployment default, has changed since this change was proposed: it was not applied and is now stale; propose it again")
	case errors.As(err, &write):
		failed("error")
		writeErrorReason(w, write.status, write.reason, write.msg)
	case errors.Is(err, store.ErrNotFound):
		failed("error")
		writeErrorReason(w, http.StatusNotFound, reasonGovernanceChangeNotFound, "governance change not found")
	default:
		failed("error")
		writeServerError(w, r, "decide governance change", err)
	}
}
