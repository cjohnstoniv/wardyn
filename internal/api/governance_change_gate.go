// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Four-eyes on governance writes. With WARDYN_GOVERNANCE_SECOND_HUMAN on, a covered write (a
// governance profile or assignment today) is decoded and validated exactly as before and then STORED
// as a pending change (migration 0126) and answered 202; it applies only when a distinct, authorised
// human approves it, in one transaction (governance_changes.go). With the switch off nothing here runs
// and every covered route answers byte for byte as it did.
//
// This file is the gate every covered write goes through, the proposal that stores one, the diff the
// reviewer reads, and the per-target table of who may approve.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// envGovernanceSecondHuman opts a deployment IN to four-eyes on governance writes: a covered write is
// held for a second human instead of applied. DEFAULT OFF, for the reason the egress switch gives
// (approvals_second_human.go): turning it on unprompted would deadlock every single-administrator
// deployment. Env-only on purpose: a setting held in the database could be switched off by the
// administrator it constrains.
const envGovernanceSecondHuman = "WARDYN_GOVERNANCE_SECOND_HUMAN"

// GovernanceSecondHumanEnabled reports whether the governance four-eyes switch is on. Exported for
// cmd/wardynd's boot checks, so the env name and the truthiness rule keep one definition.
func GovernanceSecondHumanEnabled() bool { return envEnabled(envGovernanceSecondHuman) }

// GovernanceMinApprovals is WARDYN_GOVERNANCE_MIN_APPROVALS: the fewest approvals a held change of a kind with
// more than one decider needs. Zero (unset) leaves every held change to one approver, as before.
func (s *Server) GovernanceMinApprovals() int { return s.cfg.GovernanceMinApprovals }

// defaultGovernanceChangeTTL is how long a pending change waits when the deployment sets none.
const defaultGovernanceChangeTTL = 72 * time.Hour

func (s *Server) governanceChangeTTL() time.Duration {
	if s.cfg.GovernanceChangeTTL > 0 {
		return s.cfg.GovernanceChangeTTL
	}
	return defaultGovernanceChangeTTL
}

// The closed set of target kinds (the table is governanceChangeKinds). A later lane adds a kind here
// and a row there, with no DDL: migration 0126 puts no CHECK on target_kind.
const (
	govKindUnit         = types.GovernanceTargetUnit
	govKindMembership   = types.GovernanceTargetMembership
	govKindGrant        = types.GovernanceTargetCapabilityGrant
	govKindEnforcement  = types.GovernanceTargetCapabilityEnforcement
	govKindAvailability = types.GovernanceTargetCapabilityAvailability
	govKindUserType     = types.GovernanceTargetUserTypePriority
	govKindRoleMapping  = types.GovernanceTargetRoleMapping
	govKindKeyDomain    = types.GovernanceTargetKeyDomainAssignment
	// govKindApprovalCounts is an edit of how many approvals each kind needs (governance_approval_counts.go).
	govKindApprovalCounts = types.GovernanceTargetApprovalCounts
)

// govChangeTarget is the authz.denied target of every refusal a change decision gives.
const govChangeTarget = "governance.change"

// govWriteMode is how a covered write is carried out.
type govWriteMode int

const (
	// govDirect: the switch is off. The write is applied and answered exactly as in 0.8.5.
	govDirect govWriteMode = iota
	// govBypass: the admin token wrote it. Applied directly, plus a governance.change.bypass row.
	govBypass
	// govQueue: a human wrote it. It is held unless an exemption proves it narrowing.
	govQueue
)

// isAdminTokenCaller reports whether the caller is the shared admin token, which carries no per-human
// identity: the break-glass the egress gate also exempts.
func isAdminTokenCaller(r *http.Request) bool {
	actorType, principal := actorFromRequest(r)
	return actorType == types.ActorSystem && principal == adminTokenPrincipal
}

// governanceSaveHeld reports whether a covered write by this caller would be held for a second human: the
// switch is on and the caller is not the admin token, which governanceWriteMode lets through as govBypass.
// Local mode never holds a write: governanceWriteMode refuses it there, so the editor must not word it as held.
func (s *Server) governanceSaveHeld(r *http.Request) bool {
	return envEnabled(envGovernanceSecondHuman) && !isAdminTokenCaller(r) && !s.cfg.LocalMode
}

// unitWriteMode is governanceWriteMode for the routes a unit admin may use (governance_scope.go): a
// security caller's write follows the switch, unchanged, and so does a security admin's unit-admin
// grant, so a single-admin install can create unit admins. A unit admin's write is
// govQueue whatever the switch says: held unless an exemption proves it narrowing (DESIGN-TREE §5.2).
func (s *Server) unitWriteMode(w http.ResponseWriter, r *http.Request) (govWriteMode, bool) {
	if s.isUnitAdminCaller(r.Context()) {
		return govQueue, true
	}
	return s.governanceWriteMode(w, r)
}

// governanceWriteMode decides how a covered write is carried out, having already written its own 503
// (ok=false) in local mode. The admin token is checked before local mode, so it stays the way past a
// switch local mode cannot enforce.
//
// Local mode refuses outright rather than comparing: it authenticates nobody, so the proposer and the
// approver are both client-supplied and no request there can prove a second human decided
// (requireSecondHuman argues this at length). A refusal that names the incompatibility is the same
// outcome reached honestly, once.
func (s *Server) governanceWriteMode(w http.ResponseWriter, r *http.Request) (govWriteMode, bool) {
	if !envEnabled(envGovernanceSecondHuman) {
		return govDirect, true
	}
	if isAdminTokenCaller(r) {
		return govBypass, true
	}
	if s.cfg.LocalMode {
		s.refuseGovernanceLocalMode(w)
		return govDirect, false
	}
	return govQueue, true
}

func (s *Server) refuseGovernanceLocalMode(w http.ResponseWriter) {
	writeErrorReason(w, http.StatusServiceUnavailable, reasonGovernanceSecondHumanLocalMode, envGovernanceSecondHuman+
		" cannot be enforced in local mode: local mode authenticates nobody, so both the proposer and the"+
		" approver are client-supplied and no request can prove a second human decided."+
		" Configure SSO to use this switch, or unset it")
}

// recordGovernanceBypass writes the break-glass row beside the target's own audit row: the admin
// token wrote a covered target directly (target is the target's id) or approved a change (target is
// the change id). outcome says whether the write it was spent on happened.
func (s *Server) recordGovernanceBypass(r *http.Request, kind, target, outcome string, extra map[string]any) {
	s.recordAudit(r.Context(), s.governanceBypassEvent(r, kind, target, outcome, extra))
}

// governanceBypassEvent is the break-glass row recordGovernanceBypass writes, for a write that appends it on its
// own transaction (directWriteRows).
func (s *Server) governanceBypassEvent(r *http.Request, kind, target, outcome string, extra map[string]any) types.AuditEvent {
	data := map[string]any{"reason": "admin_token_break_glass", "switch": envGovernanceSecondHuman, "target_kind": kind}
	for k, v := range extra {
		data[k] = v
	}
	actorType, principal := actorFromRequest(r)
	return s.auditEvent(nil, actorType, principal, "governance.change.bypass", target, outcome, mustJSON(data))
}

// govApprover is who may decide a change of one kind: the predicate of the tier the write was
// proposed on, never a weaker one, and the refusal reason that tier gives. scoped marks a predicate
// that reads the unit scope, which the decision re-reads under the graph lock (recheckApprover).
type govApprover struct {
	allowed func(s *Server, r *http.Request) bool
	reason  authz.Reason
	// refusal, when set, names the reason for the caller allowed refused, in place of reason.
	refusal func(s *Server, r *http.Request) authz.Reason
	scoped  bool
}

// operatorApprover is the tier of the operatorOnly routes: a super admin only. A security admin who
// tries to decide a change proposed on that tier gets the same admin_surface refusal requireOperator
// gives.
var operatorApprover = govApprover{
	allowed: func(s *Server, r *http.Request) bool { return s.isOperator(r.Context()) },
	reason:  authz.ReasonAdminSurface,
}

// securityApprover is the tier of the securityOps routes: a super admin or a security admin.
var securityApprover = govApprover{
	allowed: func(s *Server, r *http.Request) bool { return s.isSecurityOperator(r.Context()) },
	reason:  authz.ReasonSecurityAdminSurface,
}

// govKind is one row of the table of covered targets.
type govKind struct {
	approver govApprover
	// apply runs inside the decision transaction. It takes the locks it needs, compares the target as
	// it stands with ch.BaseHash (store.ErrGovernanceChangeStale on a mismatch), re-validates against
	// the current state, and writes the target through the Querier forms of the store writes. It never
	// touches the pool, and it never audits: the audit rows follow the commit.
	apply func(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error)
	// rejectAction, when set, is the kind's own row a reject writes after governance.change.reject (a
	// request kind's, governance_requests.go); empty for every other kind.
	rejectAction string
}

// govApplied is what an applied change leaves for the audit rows written after the commit.
type govApplied struct {
	action string
	target string
	data   map[string]any
	// afterCommit, when set, runs once the decision has committed and returns more audit data (a
	// role mapping's revocation of the tokens it demoted runs here, as it runs after the write today).
	afterCommit func() map[string]any
	// approvalData, when set, is the keys the governance.change.approve row gains from the approval rules.
	approvalData map[string]any
}

// governanceChangeKinds is the single table of covered targets and who may approve each. A role
// mapping is written on the operatorOnly tier, so only a super admin approves it; every other kind is
// written on securityOps.
var governanceChangeKinds = map[string]govKind{
	govKindAssistantSettings:   {approver: operatorApprover, apply: applyAssistantSettingsChange},
	govKindUnit:                {approver: securityApprover, apply: applyUnitChange},
	govKindMembership:          {approver: securityApprover, apply: applyMembershipChange},
	govKindGrant:               {approver: securityApprover, apply: applyGrantChange},
	govKindEnforcement:         {approver: securityApprover, apply: applyEnforcementChange},
	govKindAvailability:        {approver: securityApprover, apply: applyAvailabilityChange},
	govKindUserType:            {approver: securityApprover, apply: applyUserTypeChange},
	govKindRoleMapping:         {approver: operatorApprover, apply: applyRoleMappingChange},
	govKindKeyDomain:           {approver: securityApprover, apply: applyKeyDomainAssignmentChange},
	govKindEgressBaseline:      {approver: securityApprover, apply: applyEgressBaselineChange},
	govKindEgressListSource:    {approver: securityApprover, apply: applyEgressListSourceChange},
	govKindRunnerPoolUsePolicy: {approver: securityApprover, apply: applyRunnerPoolUsePolicyChange},
	govKindRemoteRunnerPeople:  {approver: securityApprover, apply: applyRemoteRunnerPeopleChange},
	govKindCredentialDelivery:  {approver: securityApprover, apply: applyCredentialDeliveryChange},
	govKindServiceIdentity:     {approver: securityApprover, apply: applyServiceIdentityChange},
	govKindRunnerTrust:         {approver: securityApprover, apply: applyRunnerTrustChange},
	govKindRunNodeRecord:       {approver: securityApprover, apply: applyRunNodeRecordChange},
	govKindBoundary:            {approver: securityApprover, apply: applyBoundaryChange},
	govKindUnitAdmin:           {approver: securityApprover, apply: applyUnitAdminChange},
	// An issuer-portal registration is a super admin's alone, held or not (delegate_governance.go).
	govKindDelegate:            {approver: operatorApprover, apply: applyDelegateChange},
	govKindRestriction:         {approver: securityApprover, apply: applyRestrictionChange},
	govKindWorkspaceOwningUnit: {approver: securityApprover, apply: applyWorkspaceOwningUnitChange},
	govKindComponentOwningUnit: {approver: securityApprover, apply: applyComponentOwningUnitChange},
	govKindApprovalRule:        {approver: securityApprover, apply: applyApprovalRuleChange},
	govKindRecording:           {approver: securityApprover, apply: applyRecordingChange},
	govKindUnitDeciders:        {approver: securityApprover, apply: applyUnitDecidersChange},
	govKindEnvelope:            {approver: securityApprover, apply: applyEnvelopeChange},
	govKindApprovalCounts:      {approver: securityApprover, apply: applyApprovalCountsChange},
	govKindAgentRules:          {approver: securityApprover, apply: applyAgentRulesChange},
	// An elevation's approver is its unit's rule (forChange, requestApprover).
	types.GovernanceTargetElevation: {apply: applyElevationChange, rejectAction: "governance.elevation.reject"},
	// An image request's approver is the met image rule at its unit (forChange, requestApprover).
	types.GovernanceTargetImageRequest: {apply: applyImageRequestChange, rejectAction: "governance.image_request.reject"},
}

// forChange is the kind as it decides one held change. A remote-hosted runner add to or removal from an
// organization pool, or an organization runner's removal from one, is held under the use-policy kind but written on the operatorOnly tier, so only a
// super admin decides it; a payload that does not decode is given the stricter tier. So is a profile
// change whose payload names a mount's host path (a kept mount is held as the sentinel, so only a
// change that adds a mount, changes a host path or makes a kept mount writable names one).
//
// A unit, membership or unit-admin change may also be decided by a unit admin governing every unit it
// touches (unitChangeApprover, governance_unit_admin.go): the same predicate decides it and shows it.
func (k govKind) forChange(ch types.GovernanceChange) govKind {
	switch ch.TargetKind {
	case govKindRunnerPoolUsePolicy:
		var held runnerPoolHeldChange
		if decodeHeldPayload(ch.Payload, &held) != nil || held.Executor != "" || held.RunnerID != "" {
			k.approver = operatorApprover
		}
	case govKindUnit:
		k.approver = unitChangeApprover(ch)
		if profilePayloadSetsHostPath(ch.Payload) {
			k.approver = operatorApprover
		}
	case govKindMembership, govKindUnitAdmin, govKindUnitDeciders:
		k.approver = unitChangeApprover(ch)
	case types.GovernanceTargetElevation:
		k.approver = requestApprover(ch, types.DeciderKindElevation)
	case types.GovernanceTargetImageRequest:
		k.approver = requestApprover(ch, types.DeciderKindImage)
	}
	return k
}

// canSeeGovernanceChange reports whether the caller may list or read a change: the approver predicate,
// so a change that only a super admin may decide is never shown to a security admin, or the person who
// proposed it, who keeps seeing their own change though a tier above theirs decides it (a unit admin's
// change of an envelope's root). It widens list, read and the pending change a refused repeat names,
// never a decision. A kind this binary does not know (a row from a newer one) is shown to nobody,
// proposer included: it cannot be decided here.
func (s *Server) canSeeGovernanceChange(r *http.Request, ch types.GovernanceChange) bool {
	k, ok := governanceChangeKinds[ch.TargetKind]
	if !ok {
		return false
	}
	if k.forChange(ch).approver.allowed(s, r) {
		return true
	}
	_, principal := actorFromRequest(r)
	return s.ownsGovernanceChange(ch, principal, oidcEmailFromContext(r.Context()))
}

// govProposal is a covered write to hold.
type govProposal struct {
	kind, op, key string
	// payload is the validated request, replayed on approval.
	payload any
	// before and after are the redacted views the reviewer reads; changed lists the field paths that
	// differ. A nil before is a create, a nil after a delete.
	before, after any
	changed       []string
	// notes are advisory sentences the reviewer reads beside the diff (a profile's omission warnings).
	notes []string
	// baseState is the target as the proposal saw it; its hash is what an approval compares.
	baseState any
	// shift is what a legacy membership delete or move may do to whose row wins (H3).
	shift legacyShift
	// belongsBy is, for a unit admin's membership add or delete, the units they are granted that its
	// subject holds another membership below (governingRoots, heldBelongsStale).
	belongsBy []uuid.UUID
	// note is a request's reason and ticket, stored with the change; nil for every other write.
	note *types.ChangeNote
	// answer, when set, writes the 202 in place of the Location header and the pending_change body: a
	// request answers with its own view, and its requester cannot read /governance/changes.
	answer func(w http.ResponseWriter, saved types.GovernanceChange)
	// warnings are advisory sentences for the proposer, carried on the 202's pending_change only (a deciders
	// write's decidersSaveWarnings); they are not stored with the change.
	warnings []string
	// review is what the check that held the write found, stored as diff.review; nil stores not_checked,
	// and a request (an elevation or an image request) stores none.
	review *changeReview
}

// heldChangeAnswer is a 202's pending_change: the held change, and the proposer's warnings when there are any.
type heldChangeAnswer struct {
	types.GovernanceChange
	Warnings []string `json:"warnings,omitempty"`
}

// proposeGovernanceChange stores p as pending and answers 202 with the pending change. A live change
// already holding the target is a 409 governance_change_pending naming it.
func (s *Server) proposeGovernanceChange(w http.ResponseWriter, r *http.Request, p govProposal) {
	payload, err := json.Marshal(p.payload)
	if err != nil {
		writeServerError(w, r, "encode governance change", err)
		return
	}
	_, proposer := actorFromRequest(r)
	review := p.review
	if review == nil && p.kind != types.GovernanceTargetElevation && p.kind != types.GovernanceTargetImageRequest {
		review = notCheckedReview()
	}
	ch := types.GovernanceChange{
		TargetKind: p.kind, Op: p.op, TargetKey: p.key,
		Payload:         payload,
		Diff:            renderGovernanceDiff(p.before, p.after, p.changed, p.notes, heldReads{shift: p.shift, belongsBy: p.belongsBy, review: review}),
		BaseHash:        computeETag(p.baseState),
		DeploymentHash:  computeETag(s.cfg.DefaultPolicy),
		ProposedBy:      proposer,
		ProposedByEmail: oidcEmailFromContext(r.Context()),
		Note:            p.note,
	}
	// A unit save drafted in an assistant session carries the session's id. The mark is informational: nothing
	// below reads it.
	draftedID, draftedBy, drafted := s.assistantProvenance(r, p.kind, p.op, p.key)
	if drafted {
		ch.DraftedWithSession = &draftedID
	}
	if ch.RequiredApprovals, ch.RequireSecurity, err = s.requiredApprovals(r.Context(), p.kind, p.key); err != nil {
		writeServerError(w, r, "read governance approval counts", err)
		return
	}
	saved, expired, err := s.cfg.Store.ProposeGovernanceChange(r.Context(), ch, s.governanceChangeTTL())
	var pending *store.ErrGovernanceChangePending
	switch {
	case errors.As(err, &pending):
		body := errorBody{Reason: reasonGovernanceChangePending,
			Error: "a change to this target is already waiting for approval: " + pending.ID.String()}
		// The held change rides in the refusal, with whether it is this proposal, so a repeat apply
		// of the same write reports it as pending. A read that fails or finds it gone leaves the
		// plain refusal, as does a held change the caller's role may not read.
		if held, gerr := s.cfg.Store.GetGovernanceChange(r.Context(), pending.ID); gerr == nil && held.State == types.GovernanceChangePending && s.canSeeGovernanceChange(r, held) {
			matches := held.Op == p.op && samePayload(held.Payload, payload)
			held = s.changeForRead(r, held)
			body.PendingChange, body.PendingChangeMatches = &held, &matches
		}
		writeJSON(w, http.StatusConflict, body)
		return
	case unknownUserTypeIf(w, err):
		return
	case errors.Is(err, store.ErrListCredentialNotLive): // the version was retired after the request's own check
		writeErrorReason(w, http.StatusBadRequest, reasonListSourceInvalid, "invalid list source: credential_id: not a staged version of this source, nor its active one")
		return
	case err != nil:
		writeServerError(w, r, "hold governance change", err)
		return
	}
	actorType, actor := actorFromRequest(r)
	for _, e := range expired {
		s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor, "governance.change.expire", e.ID.String(), "success",
			mustJSON(map[string]any{"target_kind": p.kind, "target_key": e.TargetKey})))
	}
	changed := p.changed
	if changed == nil {
		changed = []string{}
	}
	proposed := map[string]any{"target_kind": p.kind, "op": p.op, "target_key": p.key, "expires_at": saved.ExpiresAt, "changed": changed}
	if units, _, scoped := unitChangeScope(saved); scoped {
		proposed["units"] = unitIDStrings(units)
	}
	if s.GovernanceMinApprovals() > 0 && !singleDecider(p.kind) {
		proposed["required"], proposed["require_security"] = saved.RequiredApprovals, saved.RequireSecurity
	}
	if drafted {
		stampDrafted(proposed, draftedID, draftedBy)
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor, "governance.change.propose", saved.ID.String(), "success", mustJSON(proposed)))
	if p.answer != nil {
		p.answer(w, saved)
		return
	}
	w.Header().Set("Location", "/api/v1/governance/changes/"+saved.ID.String())
	writeJSON(w, http.StatusAccepted, map[string]any{"pending_change": heldChangeAnswer{s.changeForRead(r, saved), p.warnings}})
}

// samePayload reports whether two change payloads encode the same JSON value, whatever their key
// order or spacing (a stored payload is normalised by the database).
func samePayload(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && sameJSON(x, y)
}

// governanceDiffBody is a change's diff column.
type governanceDiffBody struct {
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
	Changed []string        `json:"changed"`
	// Notes are advisory, never a refusal: what a write would have returned as warnings had it not been held.
	Notes []string `json:"notes,omitempty"`
	// Activates lists the units a legacy membership delete or move may make someone's context.
	Activates []unitActivation `json:"activates,omitempty"`
	// Vacates lists the units a legacy membership move may take someone out of.
	Vacates []unitActivation `json:"vacates,omitempty"`
	// BelongsBy lists, for a unit admin's membership add or delete, the units they are granted that its
	// subject holds another membership below.
	BelongsBy []uuid.UUID `json:"belongs_by,omitempty"`
	// Review is why the change was held (changeReview); absent on a request and on a change stored
	// before reviews were.
	Review *changeReview `json:"review,omitempty"`
}

// heldReads is what a held change records for its decision to read again: a legacy shift (H3), and
// the units a unit admin's add or delete was admitted by (heldBelongsStale). review rides with them
// for the reader; no decision reads it.
type heldReads struct {
	shift     legacyShift
	belongsBy []uuid.UUID
	review    *changeReview
}

// renderGovernanceDiff is the diff stored with a change: the redacted before and after views and the
// changed field paths, rendered by the server so the console and the CLI never compute their own.
// held is a change's heldReads (none for a change that records none).
func renderGovernanceDiff(before, after any, changed, notes []string, held ...heldReads) json.RawMessage {
	body := governanceDiffBody{Changed: changed, Notes: notes}
	if len(held) > 0 {
		body.Activates, body.Vacates, body.BelongsBy = held[0].shift.activates, held[0].shift.vacates, held[0].belongsBy
		body.Review = held[0].review.settled()
	}
	if body.Changed == nil {
		body.Changed = []string{}
	}
	if before != nil {
		body.Before = mustJSON(before)
	}
	if after != nil {
		body.After = mustJSON(after)
	}
	return mustJSON(body)
}

// changedPaths lists the dotted field paths at which the JSON forms of before and after differ,
// sorted. An array is one leaf: a list that changes is reported at its own path. A nil side is every
// path of the other.
func changedPaths(before, after any) []string {
	var b, a any
	roundTripJSON(before, &b)
	roundTripJSON(after, &a)
	var out []string
	walkChanged("", b, a, &out)
	slices.Sort(out)
	return out
}

func roundTripJSON(in any, out *any) {
	if in == nil {
		return
	}
	if raw, err := json.Marshal(in); err == nil {
		_ = json.Unmarshal(raw, out)
	}
}

func walkChanged(path string, b, a any, out *[]string) {
	bm, bIsMap := b.(map[string]any)
	am, aIsMap := a.(map[string]any)
	if (bIsMap || b == nil) && (aIsMap || a == nil) && (bIsMap || aIsMap) {
		keys := map[string]bool{}
		for k := range bm {
			keys[k] = true
		}
		for k := range am {
			keys[k] = true
		}
		for k := range keys {
			walkChanged(joinPath(path, k), bm[k], am[k], out)
		}
		return
	}
	if !reflect.DeepEqual(b, a) {
		if path == "" {
			path = "(root)"
		}
		*out = append(*out, path)
	}
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// maxGovernanceRejectReasonLen bounds a rejection's reason, in characters.
const maxGovernanceRejectReasonLen = 512
