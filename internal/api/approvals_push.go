// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The control-plane half of a held git push (push_rules.require_review_paths). The proxy sidecar does the holding (internal/egress/proxy/push_hold.go) and raises
// a push_content approval through handleInternalRequestApproval. What lives here is what the control plane checks before that row exists:
//   - THE SHAPE. The scope is what the console renders on the push card, so a row is only written when it is one (types.PushContentScope.Validate).
//   - WHO IT ACTS AS. The sidecar names the credential (acts_as, a grant ref); the control plane resolves it against the run's own grants and stamps
//     acts_as_kind and acts_as_label, the principal the console shows. A raise that names a grant this run does not hold, or that carries either stamp itself,
//     is refused.
//   - THE RUN IS ATTENDED, or its policy holds. An unattended run's sidecar refuses a review-path push outright (brokered:git:push-held-unattended) unless the
//     effective policy says push_rules.hold_unattended "hold" (#3926). Refusing here too, by the same effective policy, means a sidecar that did not refuse
//     still leaves no question in front of a human that the run's policy did not ask for. An effective policy that cannot be read refuses.
// Who may DECIDE one is authorizeUserDecision's, unchanged: members are kept to egress_domain (and their own Azure DevOps escalations), so push_content is
// admin-decidable only: a member approving their own run's workflow-file edit is the exfiltration the rule exists to stop. A decision carries no decision_scope
// (decide's rule 4 refuses one on this kind): the sidecar treats an approval as covering exactly the commits the scope names.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pushContentUnattendedBody is the refusal a raise for an unattended run gets.
const pushContentUnattendedBody = "This run is unattended, so a push that needs review is refused rather than held"

// maxPushPathListsPerRun bounds the path lists one run may store, each up to
// types.PushPathListMaxBytes (owner ruling, #1087). The store charges it when
// it writes a new approval with its list, in one locked step, so it holds
// under a burst and a raise that joins a PENDING row is never charged.
const maxPushPathListsPerRun = 32

// pushPathsAuditAction is the row recordPushPathList writes and the audit
// export fills in (withPushPaths).
const pushPathsAuditAction = "approval.push_paths.record"

// admitPushContentRaise is handleInternalRequestApproval's push_content arm.
// It returns the scope to store — the sidecar's, with acts_as_kind and
// acts_as_label stamped — or writes its own 4xx and reports false. list, when
// the sidecar sent one, must be the complete path list the scope was built
// from (types.PushPathList.VerifyAgainst).
func (s *Server) admitPushContentRaise(w http.ResponseWriter, r *http.Request, claims *identity.Claims,
	raw json.RawMessage, list *types.PushPathList) (json.RawMessage, bool) {
	var scope types.PushContentScope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&scope); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidPushScope, "invalid push_content requested_scope: "+err.Error())
		return nil, false
	}
	if err := scope.Validate(); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidPushScope, "invalid push_content requested_scope: "+err.Error())
		return nil, false
	}
	if scope.ActsAsKind != "" || scope.ActsAsLabel != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidPushScope, "invalid push_content requested_scope: acts_as_kind and acts_as_label are set by the control plane")
		return nil, false
	}
	if list != nil {
		if err := list.VerifyAgainst(scope); err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidPushPathList, "invalid push_content path_list: "+err.Error())
			return nil, false
		}
	}
	if s.cfg.Store == nil {
		// #656 L1: folded into decision_scope_always_unavailable — same cause
		// (s.cfg.Store == nil), one reason.
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDecisionScopeAlwaysUnavailable, "run store unavailable")
		return nil, false
	}
	if list != nil && !s.admitPushPathList(w) {
		return nil, false
	}
	run, err := s.cfg.Store.GetRun(r.Context(), claims.RunID)
	if err != nil {
		writeServerError(w, r, "load run for push_content", err)
		return nil, false
	}
	if !run.Interactive && !s.unattendedPushHoldAllowed(r.Context(), run) {
		writeErrorReason(w, http.StatusForbidden, reasonPushContentUnattended, pushContentUnattendedBody)
		return nil, false
	}
	grants, err := s.cfg.Store.ListGrantsByRun(r.Context(), run.ID)
	if err != nil {
		writeServerError(w, r, "list run grants for push_content", err)
		return nil, false
	}
	if scope.ActsAsKind, scope.ActsAsLabel, err = s.pushActsAs(r.Context(), run, claims.Sub, grants, scope.ActsAs); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidPushScope, "invalid push_content requested_scope: "+err.Error())
		return nil, false
	}
	out, err := json.Marshal(scope)
	if err != nil {
		writeServerError(w, r, "encode push_content scope", err)
		return nil, false
	}
	return out, true
}

// unattendedPushHoldAllowed reports whether an unattended run's effective policy holds a review push
// (push_rules.hold_unattended "hold"). An effective policy that cannot be read is no: the raise is refused.
func (s *Server) unattendedPushHoldAllowed(ctx context.Context, run types.AgentRun) bool {
	env, _, ok, err := s.runEffectivePolicy(ctx, run.ID)
	return err == nil && ok && env.PushRules != nil && env.PushRules.HoldUnattended == types.HoldUnattendedHold
}

// pushActsAs resolves acts_as ("<grant kind>:<grant id>") against the run's own grants: which lane's credential the push
// uses, and the principal it belongs to.
//   - github_token: the GitHub App installation. It belongs to nobody, so the label is the run's owner, on whose behalf the push is made.
//   - git_pat: the run owner when the secret it names is in their own namespace (the one the broker reads first, internal/broker's ownerOf), otherwise the operator's shared secret, labelled PushActsAsOperator.
//   - the Azure DevOps Entra lane's api_key grant (the one whose secret is the types.ADOEntraAccessTokenSecret sentinel): the person's own bearer, resolved for the run's owner, so the label is the run owner.
//
// ponytail: labels are principals as runs record them (AgentRun.CreatedBy);
// resolve to a display name when a people directory exists to ask.
func (s *Server) pushActsAs(ctx context.Context, run types.AgentRun, subject string,
	grants []types.CredentialGrant, actsAs string) (kind, label string, err error) {
	gk, rawID, _ := strings.Cut(actsAs, ":")
	id, perr := uuid.Parse(rawID)
	i := slices.IndexFunc(grants, func(g types.CredentialGrant) bool { return g.ID == id })
	if perr != nil || i < 0 || string(grants[i].Spec.Kind) != gk {
		return "", "", fmt.Errorf("acts_as %q names no %s grant of this run", actsAs, gk)
	}
	switch grants[i].Spec.Kind {
	case types.GrantGitHubToken:
		return types.PushActsAsGitHubApp, run.CreatedBy, nil
	case types.GrantGitPAT:
		pat, serr := types.DecodeGitPATScope(grants[i].Spec.Scope)
		if serr != nil {
			return "", "", fmt.Errorf("acts_as %q: %w", actsAs, serr)
		}
		secret := pat.SecretName
		if subject != "" && s.cfg.Secrets != nil {
			if names, lerr := s.cfg.Secrets.For(subject).List(ctx); lerr == nil && slices.Contains(names, secret) {
				return types.PushActsAsGitPAT, run.CreatedBy, nil
			}
		}
		return types.PushActsAsGitPAT, types.PushActsAsOperator, nil
	case types.GrantAPIKey:
		if rule, rerr := injectionRuleFromScope(grants[i].Spec.Scope); rerr == nil && rule.SecretName == types.ADOEntraAccessTokenSecret {
			return types.PushActsAsADOEntra, run.CreatedBy, nil
		}
	}
	return "", "", fmt.Errorf("acts_as %q is not a credential a push authenticates with", actsAs)
}

// admitPushPathList refuses a path list the store cannot keep, before any
// approval row exists.
func (s *Server) admitPushPathList(w http.ResponseWriter) bool {
	if _, ok := s.cfg.Store.(store.PushPathListStore); !ok {
		// #656 L1: folded into push_path_lists_require_postgres — same cause
		// (the store does not implement store.PushPathListStore), one reason.
		writeErrorReason(w, http.StatusServiceUnavailable, reasonPushPathListsRequirePostgres, "push path list store unavailable")
		return false
	}
	return true
}

const pushPathListCapBody = "This run has held too many pushes for review; no more will be accepted"

// withPushPathList puts a raise's verified list on ctx for the store, which
// writes it and its audit row with a new approval in one transaction, so no
// question is PENDING without its list, and charges the run's limit there
// (store.WithPushPathList).
func (s *Server) withPushPathList(ctx context.Context, claims *identity.Claims, req types.ApprovalRequest, l types.PushPathList) context.Context {
	return store.WithPushPathList(ctx, store.PushPathListRaise{List: l, Limit: maxPushPathListsPerRun,
		Audit: s.pushPathsAuditRow(ctx, claims, req, l)})
}

// pushPathsAuditRow is the row that records ap's list in the run's audit
// trail. It carries the list's digest, not the list: it is chained and fans
// out to every SIEM sink, so it stays small, and the audit export fills the
// paths in from the stored row (withPushPaths).
func (s *Server) pushPathsAuditRow(ctx context.Context, claims *identity.Claims, ap types.ApprovalRequest, l types.PushPathList) types.AuditEvent {
	var scope types.PushContentScope
	_ = json.Unmarshal(ap.RequestedScope, &scope)
	return s.stampAuditEvent(ctx, s.auditEvent(&ap.RunID, types.ActorAgent, claims.SPIFFEID, pushPathsAuditAction,
		ap.ID.String(), "success", mustJSON(map[string]any{
			"approval_id": ap.ID.String(), "truncated": l.Truncated, "paths_total": scope.PathsTotal,
			"paths_digest": scope.PathsDigest, "stored_list_digest": types.PushPathsDigest(l.Paths),
		})))
}

// recordPushPathList keeps a raise's verified list with the approval it was
// answered with when the store did not write it with that row: a row raised
// without a list that this raise joined, or a store that keeps lists apart
// from rows. The list and its audit row are one write; a list already stored
// is kept as it is.
//
// A raise whose list the run's limit refuses expires that approval, so no
// question is left in front of a human without its list.
func (s *Server) recordPushPathList(w http.ResponseWriter, r *http.Request, claims *identity.Claims,
	ap types.ApprovalRequest, l types.PushPathList) bool {
	ev := s.pushPathsAuditRow(r.Context(), claims, ap, l)
	_, err := s.cfg.Store.(store.PushPathListStore).RecordPushPathList(r.Context(), ap.ID, ap.RunID, l, maxPushPathListsPerRun, &ev)
	if errors.Is(err, store.ErrPushPathListCap) {
		if xerr := s.cfg.Approvals.ExpireOne(r.Context(), ap.ID, claims.SPIFFEID, "push_path_list_cap"); xerr != nil && !errors.Is(xerr, types.ErrApprovalAlreadyDecided) {
			writeServerError(w, r, "expire a push_content approval past the path-list cap", xerr)
			return false
		}
		writeErrorReason(w, http.StatusTooManyRequests, reasonPushPathListCapReached, pushPathListCapBody)
		return false
	}
	if err != nil {
		writeServerError(w, r, "store push path list", err)
		return false
	}
	return true
}

// withPushPaths is an approval.push_paths.record row as the audit export
// shows it: the stored list inlined as data.paths, read one row at a time so
// the export's memory stays one page plus one list. The chained row's
// stored_list_digest was fixed when the list was stored, so a reader checks
// the inlined paths against it (types.PushPathsDigest) and a list altered in
// push_content_paths since no longer matches. A list that cannot be read is an
// error: the export fails (handleExportAudit) instead of showing the row as if
// it had no paths, since a reader could not tell that from an incomplete one.
// A row an enrolled device forwarded names the device's own approval, whose
// list stays on the device: it is marked paths_unavailable held_on_device
// whatever its target, instead of being looked up here, where no list could
// ever be found.
func (s *Server) withPushPaths(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	var data map[string]json.RawMessage
	if json.Unmarshal(ev.Data, &data) != nil {
		return ev, nil
	}
	if ev.DeviceID != nil {
		data["paths_unavailable"] = mustJSON("held_on_device")
		ev.Data = mustJSON(data)
		return ev, nil
	}
	lists, ok := s.cfg.Store.(store.PushPathListStore)
	id, perr := uuid.Parse(ev.Target)
	if !ok || perr != nil {
		return ev, nil
	}
	l, err := lists.GetPushPathList(ctx, id)
	if err != nil {
		return ev, fmt.Errorf("read path list of approval %s: %w", ev.Target, err)
	}
	data["paths"] = mustJSON(l.Paths)
	ev.Data = mustJSON(data)
	return ev, nil
}

// handleGetPushPathList returns a push_content approval's complete path list
// (GET /approvals/{id}/paths) to whoever GET /approvals shows the approval to:
// the security tier, the run's owner, or a decider its unit's rule names for
// the hold. Anyone else gets the byte-identical 404 a missing approval gets.
// The row is immutable and read whatever state the run is in, so the list
// outlives the run.
func (s *Server) handleGetPushPathList(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "approval")
	if !ok {
		return
	}
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if notFoundIf(w, err, "approval", reasonApprovalNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "get approval", err)
		return
	}
	if run, rerr := s.cfg.Store.GetRun(r.Context(), ap.RunID); rerr != nil || !(s.ownsRunOrAdmin(r, run) || s.decidesApproval(r, ap, run)) {
		// #656 slice 3: the SAME reasonApprovalNotFound notFoundIf's own 404
		// above carries — TestPushPathListRouteVisibility pins this 404
		// byte-identical to notFoundIf's for a genuinely missing approval, so
		// a foreign approval and a missing one stay indistinguishable (no
		// existence oracle), reason included.
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return
	}
	if ap.Kind != types.ApprovalPushContent {
		writeErrorReason(w, http.StatusBadRequest, reasonPushNotHeld, "approval is not a held push")
		return
	}
	lists, ok := s.cfg.Store.(store.PushPathListStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonPushPathListsRequirePostgres, "push path lists require the Postgres store backend")
		return
	}
	l, err := lists.GetPushPathList(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		// Raised by a previous-release sidecar, which sent no list: the
		// scope's own paths are all there is.
		var scope types.PushContentScope
		if err = json.Unmarshal(ap.RequestedScope, &scope); err == nil {
			l = types.PushPathList{Paths: scope.Paths, Truncated: scope.PathsTotal > len(scope.Paths)}
		}
	}
	if err != nil {
		writeServerError(w, r, "get push path list", err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}
