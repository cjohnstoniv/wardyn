// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The restriction write surface: POST /governance/restrictions, PUT and DELETE
// /governance/restrictions/{id}, on the security tier (routes.go). A write is a covered governance
// write: held for a second human when WARDYN_GOVERNANCE_SECOND_HUMAN is on, except a create that names no
// allowed_domains and a replacement that is at least as strict as what it replaces
// (restrictionAtLeastAsStrict). A create that names allowed_domains is held, as a first list on an update
// is: it is met with each run's own list and can admit a host the run's policy did not allow exactly. A
// delete is always held: it frees the people it bound.

const (
	govKindRestriction      = types.GovernanceTargetRestriction
	restrictionWriteAction  = "governance.restriction.write"
	restrictionDeleteAction = "governance.restriction.delete"
)

// mountGovernanceRestrictionRoutes registers the restriction routes on the securityOps group.
func (s *Server) mountGovernanceRestrictionRoutes(securityOps chi.Router) {
	securityOps.Post("/governance/restrictions", s.handleCreateRestriction)
	securityOps.Put("/governance/restrictions/{id}", s.handleUpdateRestriction)
	securityOps.Delete("/governance/restrictions/{id}", s.handleDeleteRestriction)
}

// restrictionView is a restriction as GET /governance lists it: the restriction and how many people
// (members) it names.
type restrictionView struct {
	types.Restriction
	People int `json:"people"`
}

func restrictionViews(list []types.Restriction) []restrictionView {
	out := make([]restrictionView, len(list))
	for i, r := range list {
		out[i] = restrictionView{Restriction: r, People: len(r.Members)}
	}
	return out
}

// restrictionState is the part of a restriction a write replaces and an approval compares: its members
// in a fixed order.
func restrictionState(r types.Restriction) types.RestrictionWrite {
	m := slices.Clone(r.Members)
	sortRestrictionMembers(m)
	return types.RestrictionWrite{Name: r.Name, Spec: r.Spec, Limits: r.Limits, Contact: r.Contact, Members: m}
}

func sortRestrictionMembers(m []types.RestrictionMember) {
	slices.SortFunc(m, func(a, b types.RestrictionMember) int {
		return strings.Compare(string(a.SubjectType)+"\x00"+a.Subject, string(b.SubjectType)+"\x00"+b.Subject)
	})
}

// restrictionAsSpec is the knobs a restriction names, as the policy the shared validator judges.
func restrictionAsSpec(sp types.RestrictionSpec) types.RunPolicySpec {
	spec := types.RunPolicySpec{MinConfinementClass: types.CC1}
	if sp.DeniedDomains != nil {
		spec.DeniedDomains = *sp.DeniedDomains
	}
	if sp.FirstUseApproval != nil {
		spec.FirstUseApproval = *sp.FirstUseApproval
	}
	if sp.FirstUseHoldSeconds != nil {
		spec.FirstUseHoldSeconds = *sp.FirstUseHoldSeconds
	}
	if sp.MaxHolds != nil {
		spec.MaxHolds = *sp.MaxHolds
	}
	if sp.MinConfinementClass != nil {
		spec.MinConfinementClass = *sp.MinConfinementClass
	}
	if sp.AutoStopAfterSec != nil {
		spec.AutoStopAfterSec = *sp.AutoStopAfterSec
	}
	if sp.AllowedDomains != nil {
		spec.AllowedDomains = *sp.AllowedDomains
	}
	if sp.ToolRules != nil {
		spec.ToolRules = *sp.ToolRules
	}
	spec.Desktop = sp.Desktop
	if sp.Recording != nil {
		spec.Recording = *sp.Recording
	}
	return spec
}

// validateRestriction refuses a write a restriction cannot hold, and normalizes it: the name is
// trimmed, an all-empty contact is none, the members are canonical and de-duplicated. A bool is
// refused when true: a restriction only turns a permission off.
func validateRestriction(b *types.RestrictionWrite) error {
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || len(b.Name) > maxGovernanceUnitNameLen {
		return fmt.Errorf("name: required, at most %d characters", maxGovernanceUnitNameLen)
	}
	if err := types.RestrictionBoolsFalseOnly(b.Spec, b.Limits); err != nil {
		return err
	}
	if b.Spec.DataOut != nil {
		if err := validateDataOut(*b.Spec.DataOut); err != nil {
			return err
		}
	}
	if b.Contact != nil && b.Contact.IsZero() {
		b.Contact = nil
	}
	if b.Contact != nil {
		if err := policyref.Validate(*b.Contact); err != nil {
			return err
		}
	}
	eff, err := restrictionEffective(b.Spec, b.Limits)
	if err != nil {
		return err
	}
	spec := restrictionAsSpec(b.Spec)
	if b.Spec.PushRules != nil {
		spec.PushRules = eff.Ceiling.PushRules // the composer's own conversion of the overlay
	}
	if err := validateAuthoredPolicySpec(spec); err != nil {
		return err
	}
	if err := validateVCSCaps(b.Spec.AzureDevOpsCapabilities, b.Spec.GitHubCapabilities); err != nil {
		return err
	}
	for i, g := range b.Spec.WithheldGrants {
		if err := authoredGrantRefusal(fmt.Sprintf("withheld_grants[%d]", i), g); err != nil {
			return err
		}
		if _, ok := withheldGrantKinds[g.Kind]; !ok {
			return fmt.Errorf("withheld_grants[%d]: unknown grant kind %q", i, g.Kind)
		}
		if !withheldScopeless(g.Scope) && !validWithheldScope(g) {
			return fmt.Errorf("withheld_grants[%d]: the scope does not decode into a usable pairing", i)
		}
	}
	if msg := governanceLimitsRefusal(eff.Limits); msg != "" {
		return errors.New(msg)
	}
	members := make([]types.RestrictionMember, 0, len(b.Members))
	for _, m := range b.Members {
		a := types.GovernanceMembership{SubjectType: m.SubjectType, Subject: m.Subject, UnitID: uuid.New()}
		if err := validateGovernanceMembership(&a); err != nil {
			return fmt.Errorf("members: %w", err)
		}
		m = types.RestrictionMember{SubjectType: a.SubjectType, Subject: a.Subject}
		if !slices.Contains(members, m) {
			members = append(members, m)
		}
	}
	sortRestrictionMembers(members)
	b.Members = members
	return nil
}

var withheldGrantKinds = map[types.GrantKind]struct{}{
	types.GrantAPIKey: {}, types.GrantGitPAT: {}, types.GrantSSHKey: {}, types.GrantEnvSecret: {},
	types.GrantFileSecret: {}, types.GrantGitHubToken: {}, types.GrantCloudSTS: {},
}

// validWithheldScope reports whether a scoped withheld entry names a pairing that decodes.
func validWithheldScope(g types.GrantSpec) bool {
	_, _, _, _, err := storedSecretGrantPairing(g)
	return err == nil
}

// restrictionEffective is a restriction's spec and limits met into the unbounded authority: what it
// leaves a person, as the order composer.Leq compares. That authority already confines Git pushes to the
// branch namespace, denies first use and holds at the default limits, so a restriction's own limits on
// those read as nothing there; restrictionAuthoredWidens compares them as written.
func restrictionEffective(sp types.RestrictionSpec, l types.RestrictionLimits) (composer.Authority, error) {
	top := composer.Authority{
		Ceiling: types.RunPolicySpec{AllowAllEgress: true},
		Limits: types.GovernanceLimits{LocalSelfDefinedComponents: true, AllowChildRuns: true,
			RunLimits: types.RunLimits{AllowNoEnd: true, UserChangesLimits: true}},
	}
	out, _, err := composer.ApplyRestrictionOverlay(top, composer.Overlay{Ceiling: sp.Overlay(), Limits: l.Overlay()})
	return out, err
}

// restrictionAtLeastAsStrict reports whether replacing old by next is exempt from a second human:
// every old deny is kept (composer.Leq over what each leaves a person open to all egress), next's
// allowlist is within old's on the whole entry, host, port and literal (composer.AllowlistWithin over the
// lists as written: what each leaves a person with an allowlist of their own, and the entries the open
// reading does not seed), the contact is unchanged (a contact is who a refused person is told to ask), and
// next covers every member old does, or everyone, and next keeps each push, first-use and hold limit old
// authored at least as tight (restrictionAuthoredWidens). Both read an allowlist as a desktop VM run does, with
// the port rule on, so a bare entry reaches 80 and 443 only; a change that narrows a container run with
// the rule off can be held for a second human, and that false hold is intended. A first allowlist, where
// old named none, always waits for a second human: there is no old list to judge it within, and it is met
// with each run's own list.
func restrictionAtLeastAsStrict(old types.Restriction, next types.RestrictionWrite) bool {
	a, err := restrictionEffective(next.Spec, next.Limits)
	if err != nil {
		return false
	}
	b, err := restrictionEffective(old.Spec, old.Limits)
	if err != nil {
		return false
	}
	if !composer.Leq(a.Ceiling, b.Ceiling, a.Limits, b.Limits) || !sameJSON(old.Contact, next.Contact) {
		return false
	}
	if len(restrictionAuthoredWidens(old.Spec, next.Spec)) > 0 {
		return false
	}
	if old.Spec.AllowedDomains == nil && next.Spec.AllowedDomains != nil {
		return false
	}
	if ol := old.Spec.AllowedDomains; ol != nil && (next.Spec.AllowedDomains == nil || !composer.AllowlistWithin(*next.Spec.AllowedDomains, *ol)) {
		return false
	}
	for _, g := range old.Spec.WithheldGrants {
		if !grantWithheldBy(g, next.Spec.WithheldGrants) {
			return false
		}
	}
	if !vcsCapsAtLeastAsStrict(old.Spec, next.Spec) {
		return false
	}
	if slices.Contains(next.Members, types.RestrictionMember{SubjectType: types.CapabilitySubjectAll}) {
		return true
	}
	for _, m := range old.Members {
		if !slices.Contains(next.Members, m) {
			return false
		}
	}
	return true
}

// The runtime meaning of an explicit zero first_use_hold_seconds and max_holds (the proxy's built-in
// defaults; composer's normFirstUseHold and normMaxHolds). Validation keeps a present value within the
// runtime ceilings, so no cap is applied here.
const (
	restrictionHoldSecondsAtZero = int(types.HoldWindowEgress / time.Second)
	restrictionMaxHoldsAtZero    = 16
)

// restrictionAuthoredWidens names each limit old authors that next drops or loosens, compared as written
// rather than through restrictionEffective, where push confinement, a first-use denial and the default hold
// limits are already in place and dropping one would compare equal while freeing a member whose own unit
// allows more. A dropped limit always widens: no default stands in for an absent one. git_push_any_branch
// is only ever false (validation refuses true), so false to absent widens; first_use_approval widens to a
// lower rank; first_use_hold_seconds and max_holds widen to a larger value as the runtime reads it, where 0
// is the built-in default. restrictionAtLeastAsStrict, its locked recheck and restrictionReview all read it.
func restrictionAuthoredWidens(old, next types.RestrictionSpec) []string {
	var out []string
	if falseOnlyBound(old.GitPushAnyBranch) && !falseOnlyBound(next.GitPushAnyBranch) {
		out = append(out, "git_push_any_branch")
	}
	if o, n := old.FirstUseApproval, next.FirstUseApproval; o != nil && (n == nil || restrictionFirstUseRank(*n) < restrictionFirstUseRank(*o)) {
		out = append(out, "first_use_approval")
	}
	if authoredLimitLoosens(old.FirstUseHoldSeconds, next.FirstUseHoldSeconds, restrictionHoldSecondsAtZero) {
		out = append(out, "first_use_hold_seconds")
	}
	if authoredLimitLoosens(old.MaxHolds, next.MaxHolds, restrictionMaxHoldsAtZero) {
		out = append(out, "max_holds")
	}
	return out
}

// falseOnlyBound reports whether a false-only restriction bool is set, and so turns its permission off.
func falseOnlyBound(p *bool) bool { return p != nil && !*p }

// restrictionFirstUseRank ranks a first-use mode by strictness as the meet does (always_deny highest; an
// empty or unknown mode reads as always_deny).
func restrictionFirstUseRank(m types.FirstUseMode) int {
	switch m.Normalize() {
	case types.FirstUseAlwaysDeny:
		return 3
	case types.FirstUseDenyWithReview:
		return 2
	default:
		return 1
	}
}

// authoredLimitLoosens reports whether an upper limit old authors is dropped by next or raised, each
// present value read as the runtime does (zero, or less, is atZero).
func authoredLimitLoosens(old, next *int, atZero int) bool {
	if old == nil {
		return false
	}
	if next == nil {
		return true
	}
	at := func(x int) int {
		if x <= 0 {
			return atZero
		}
		return x
	}
	return at(*next) > at(*old)
}

// restrictionReview is restrictionAtLeastAsStrict's sibling for a replacement it holds: every reason
// it is not at least as strict, collected rather than stopping at the first. It never decides; the
// hold is restrictionAtLeastAsStrict's. A spec that does not decode is not_checked.
func restrictionReview(old types.Restriction, next types.RestrictionWrite) *changeReview {
	a, err := restrictionEffective(next.Spec, next.Limits)
	if err != nil {
		return notCheckedReview()
	}
	b, err := restrictionEffective(old.Spec, old.Limits)
	if err != nil {
		return notCheckedReview()
	}
	var widens []composer.Widening
	var held []string
	if old.Spec.AllowedDomains == nil && next.Spec.AllowedDomains != nil && b.Ceiling.AllowAllEgress {
		// A first allowlist is seeded into the open reading only where open egress reaches it, so
		// against an old that allows all egress it widens nothing; Leq, comparing the lists as
		// written, would name every entry. It is held as first_allowlist below.
		a.Ceiling.AllowedDomains = b.Ceiling.AllowedDomains
	}
	if !composer.Leq(a.Ceiling, b.Ceiling, a.Limits, b.Limits) {
		widens = composer.LeqWidenings(a.Ceiling, b.Ceiling)
		if len(widens) == 0 {
			widens = append(widens, composer.Widening{Field: wideningLimits})
		}
	}
	for _, f := range restrictionAuthoredWidens(old.Spec, next.Spec) {
		widens = addWidening(widens, f, nil)
	}
	if !sameJSON(old.Contact, next.Contact) {
		held = append(held, heldContact)
	}
	if old.Spec.AllowedDomains == nil && next.Spec.AllowedDomains != nil {
		held = append(held, heldFirstAllowlist)
	}
	if ol := old.Spec.AllowedDomains; ol != nil && (next.Spec.AllowedDomains == nil || !composer.AllowlistWithin(*next.Spec.AllowedDomains, *ol)) {
		var outside []string
		if next.Spec.AllowedDomains != nil {
			for _, e := range *next.Spec.AllowedDomains {
				if !composer.AllowlistWithin([]string{e}, *ol) && !slices.Contains(outside, e) {
					outside = append(outside, e)
				}
			}
		}
		widens = addWidening(widens, wideningAllowedDomains, outside)
	}
	if slices.ContainsFunc(old.Spec.WithheldGrants, func(g types.GrantSpec) bool { return !grantWithheldBy(g, next.Spec.WithheldGrants) }) {
		widens = addWidening(widens, wideningWithheldGrants, nil)
	}
	if !vcsCapsAtLeastAsStrict(old.Spec, next.Spec) {
		widens = addWidening(widens, wideningVCS, nil)
	}
	if !slices.Contains(next.Members, types.RestrictionMember{SubjectType: types.CapabilitySubjectAll}) &&
		slices.ContainsFunc(old.Members, func(m types.RestrictionMember) bool { return !slices.Contains(next.Members, m) }) {
		widens = addWidening(widens, wideningMembers, nil)
	}
	return reviewFrom(widens, held, true)
}

func (s *Server) handleCreateRestriction(w http.ResponseWriter, r *http.Request) {
	s.writeRestriction(w, r, uuid.New(), true)
}

func (s *Server) handleUpdateRestriction(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "restriction")
	if !ok {
		return
	}
	s.writeRestriction(w, r, id, false)
}

// writeRestriction is the create (POST) and the full replace (PUT, members included) of restriction id.
func (s *Server) writeRestriction(w http.ResponseWriter, r *http.Request, id uuid.UUID, create bool) {
	rs, ok := s.restrictionStore()
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonRestrictionInvalid, "this store keeps no restrictions")
		return
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	var body types.RestrictionWrite
	if msg := decodeStrictMsg(w, r, &body); msg != "" {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonRestrictionInvalid, msg)
		return
	}
	if err := validateRestriction(&body); err != nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonRestrictionInvalid, err.Error())
		return
	}
	if b := body.Limits.RequiredImageSigners; b != nil {
		if msg := s.requiredImageSignersRefusal(r.Context(), nil, "limits.required_image_signers", *b); msg != "" {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonRestrictionInvalid, msg)
			return
		}
	}
	var cur types.Restriction
	if !create {
		var err error
		if cur, err = rs.GetRestriction(r.Context(), id); notFoundIf(w, err, "restriction", reasonRestrictionNotFound) {
			return
		} else if err != nil {
			writeServerError(w, r, "read restriction", err)
			return
		}
	}
	if mode == govQueue && (create && body.Spec.AllowedDomains != nil || !create && !restrictionAtLeastAsStrict(cur, body)) {
		s.holdRestrictionWrite(w, r, id, create, cur, body)
		return
	}
	var saved types.Restriction
	err := s.writeGovernance(r.Context(), func(q store.Querier) (err error) {
		saved, err = putRestrictionQ(r.Context(), q, id, create, mode == govQueue, &cur, body, principalFromRequest(r))
		return err
	})
	if errors.Is(err, errHoldForApproval) {
		// The restriction changed since it was read, and this write is no longer as strict as it now is.
		s.holdRestrictionWrite(w, r, id, create, cur, body)
		return
	}
	if notFoundIf(w, err, "restriction", reasonRestrictionNotFound) {
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonRestrictionInvalid, fmt.Sprintf("a restriction named %q already exists", body.Name))
		return
	}
	if err != nil {
		writeServerError(w, r, "write restriction", err)
		return
	}
	var before any
	if !create {
		before = restrictionState(cur)
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		restrictionWriteAction, id.String(), "success", mustJSON(restrictionAuditData(saved, before, body))))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindRestriction, id.String(), "success", nil)
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	writeJSON(w, status, saved)
}

// holdRestrictionWrite stores the replacement of restriction id, cur as the proposal saw it, by body as
// a pending change. A create stores the new restriction body under its new id; it has no cur.
func (s *Server) holdRestrictionWrite(w http.ResponseWriter, r *http.Request, id uuid.UUID, create bool, cur types.Restriction, body types.RestrictionWrite) {
	if create {
		s.proposeGovernanceChange(w, r, govProposal{kind: govKindRestriction, op: "create", key: id.String(),
			payload: restrictionChangePayload{ID: id, Write: &body}, after: body, changed: changedPaths(nil, body),
			review: restrictionHeldReview(true, cur, body)})
		return
	}
	s.proposeGovernanceChange(w, r, govProposal{kind: govKindRestriction, op: "update", key: id.String(),
		payload: restrictionChangePayload{ID: id, Write: &body},
		before:  restrictionState(cur), after: body, changed: changedPaths(restrictionState(cur), body), baseState: restrictionState(cur),
		review: restrictionHeldReview(false, cur, body)})
}

// putRestrictionQ is a direct restriction write on q, under the target lock a held change's approval
// takes. A replacement reads the restriction and its members as they now stand into cur, and with held
// writes on (queue) answers errHoldForApproval unless body is still at least as strict as that, not
// only as what the handler read before the transaction.
func putRestrictionQ(ctx context.Context, q store.Querier, id uuid.UUID, create, queue bool, cur *types.Restriction,
	body types.RestrictionWrite, by string) (types.Restriction, error) {
	if err := store.LockGovernanceTarget(ctx, q, govKindRestriction, id.String()); err != nil {
		return types.Restriction{}, err
	}
	if !create {
		now, err := store.GetRestrictionQ(ctx, q, id)
		if err != nil {
			return types.Restriction{}, err
		}
		*cur = now
		if queue && !restrictionAtLeastAsStrict(now, body) {
			return types.Restriction{}, errHoldForApproval
		}
	}
	return store.PutRestrictionQ(ctx, q, types.Restriction{ID: id, Name: body.Name, Spec: body.Spec, Limits: body.Limits,
		Contact: body.Contact, Members: body.Members}, by)
}

func restrictionAuditData(saved types.Restriction, before any, after types.RestrictionWrite) map[string]any {
	return map[string]any{"name": saved.Name, "members": len(saved.Members), "changed": changedPaths(before, after)}
}

// handleDeleteRestriction removes a restriction (204). It is always held under the second-human
// switch: deleting one frees every person it bound.
func (s *Server) handleDeleteRestriction(w http.ResponseWriter, r *http.Request) {
	rs, ok := s.restrictionStore()
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonRestrictionInvalid, "this store keeps no restrictions")
		return
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	id, ok := parseIDParam(w, r, "id", "restriction")
	if !ok {
		return
	}
	cur, err := rs.GetRestriction(r.Context(), id)
	if notFoundIf(w, err, "restriction", reasonRestrictionNotFound) {
		return
	} else if err != nil {
		writeServerError(w, r, "read restriction", err)
		return
	}
	if mode == govQueue {
		s.proposeGovernanceChange(w, r, govProposal{kind: govKindRestriction, op: "delete", key: id.String(),
			payload: restrictionChangePayload{ID: id}, before: restrictionState(cur), changed: changedPaths(restrictionState(cur), nil),
			baseState: restrictionState(cur)})
		return
	}
	if _, err := rs.DeleteRestriction(r.Context(), id); err != nil {
		if notFoundIf(w, err, "restriction", reasonRestrictionNotFound) {
			return
		}
		writeServerError(w, r, "delete restriction", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		restrictionDeleteAction, id.String(), "success", mustJSON(map[string]any{"name": cur.Name})))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindRestriction, id.String(), "success", nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// restrictionChangePayload is a held restriction write: Write nil is a delete. A create is held only when it names allowed_domains.
type restrictionChangePayload struct {
	ID    uuid.UUID               `json:"id"`
	Write *types.RestrictionWrite `json:"write,omitempty"`
}

// applyRestrictionChange applies a held restriction create, update or delete inside the decision
// transaction: the target lock, the restriction as it now stands compared with what the proposal
// reviewed (a create finds none under its id), then the write on q.
func applyRestrictionChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var p restrictionChangePayload
	if err := decodeHeldPayload(ch.Payload, &p); err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: payload: %w", ch.ID, err)
	}
	if err := store.LockGovernanceTarget(ctx, q, govKindRestriction, p.ID.String()); err != nil {
		return govApplied{}, err
	}
	cur, err := store.GetRestrictionQ(ctx, q, p.ID)
	create := ch.Op == "create"
	var before any
	switch {
	case create && err == nil:
		return govApplied{}, store.ErrGovernanceChangeStale
	case create && errors.Is(err, store.ErrNotFound):
	case errors.Is(err, store.ErrNotFound):
		return govApplied{}, store.ErrGovernanceChangeStale
	case err != nil:
		return govApplied{}, err
	default:
		before = restrictionState(cur)
		if computeETag(before) != ch.BaseHash {
			return govApplied{}, store.ErrGovernanceChangeStale
		}
	}
	if ch.Op == "delete" {
		if _, err := store.DeleteRestrictionQ(ctx, q, p.ID); err != nil {
			return govApplied{}, err
		}
		return govApplied{action: restrictionDeleteAction, target: p.ID.String(), data: map[string]any{"name": cur.Name}}, nil
	}
	if p.Write == nil {
		return govApplied{}, fmt.Errorf("governance change %s: an update with no body", ch.ID)
	}
	held := *p.Write
	if err := validateRestriction(&held); err != nil {
		return govApplied{}, writeRefusal(http.StatusUnprocessableEntity, reasonRestrictionInvalid, "%s", err.Error())
	}
	if b := held.Limits.RequiredImageSigners; b != nil {
		if msg := s.requiredImageSignersRefusal(ctx, q, "limits.required_image_signers", *b); msg != "" {
			return govApplied{}, writeRefusal(http.StatusUnprocessableEntity, reasonRestrictionInvalid, "%s", msg)
		}
	}
	saved, err := store.PutRestrictionQ(ctx, q, types.Restriction{ID: p.ID, Name: held.Name, Spec: held.Spec, Limits: held.Limits,
		Contact: held.Contact, Members: held.Members}, ch.ProposedBy)
	if errors.Is(err, store.ErrConflict) {
		return govApplied{}, writeRefusal(http.StatusConflict, reasonRestrictionInvalid, "a restriction named %q already exists", held.Name)
	}
	if err != nil {
		return govApplied{}, err
	}
	return govApplied{action: restrictionWriteAction, target: p.ID.String(), data: restrictionAuditData(saved, before, held)}, nil
}
