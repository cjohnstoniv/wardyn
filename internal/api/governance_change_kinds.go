// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The two target kinds gov4-b1 covers: a governance profile (create, update, delete) and a governance
// assignment (upsert, delete). For each, the half that HOLDS a write (decode and validation are the
// handler's own, unchanged; here the write is run as a dry run, abandoned, and stored as a pending
// change with its diff) and the half that APPLIES a held one inside the decision transaction. Both
// halves call the store's Querier forms, so a held change runs the same SQL a direct write does.
package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errHoldForApproval is the sentinel a build callback returns to abandon the transaction that would
// have stored a write, because the write is to be held for a second human instead.
var errHoldForApproval = errors.New("api: the write is held for a second human")

// sameJSON reports whether two values have the same JSON form: the comparison a stored row (which has
// round-tripped through the database) and a decoded request need, where nil and empty collapse.
func sameJSON(a, b any) bool {
	ea := computeETag(a)
	return ea != "" && ea == computeETag(b)
}

// ── governance profiles ──────────────────────────────────────────────────────

// unitChangePayload is a held profile write: the validated request body, with each optional member
// present only when the caller sent it (absent keeps the stored value, null clears it, so the two must
// stay distinguishable when the payload is replayed).
type unitChangePayload struct {
	Name          string                 `json:"name"`
	Mode          string                 `json:"mode,omitempty"`
	Ceiling       types.RunPolicySpec    `json:"ceiling"`
	Limits        types.GovernanceLimits `json:"limits"`
	Contact       json.RawMessage        `json:"contact,omitempty"`
	ParentID      json.RawMessage        `json:"parent_id,omitempty"`
	Overlay       json.RawMessage        `json:"overlay,omitempty"`
	OverlayLimits json.RawMessage        `json:"overlay_limits,omitempty"`
	LockedKnobs   *[]string              `json:"locked_knobs,omitempty"`
	// DomainReasons is the request's map as sent: absent when it omitted the map (a payload from before reasons
	// existed reads the same), which keeps the stored reasons at apply.
	DomainReasons *map[string]string `json:"domain_reasons,omitempty"`
}

func unitPayloadOf(req governanceUnitRequest) unitChangePayload {
	return unitChangePayload{
		Name: req.Name, Mode: req.Mode, Ceiling: req.Ceiling, Limits: req.Limits,
		Contact: req.Contact, ParentID: req.ParentID, Overlay: req.Overlay, OverlayLimits: req.OverlayLimits,
		LockedKnobs: req.LockedKnobs, DomainReasons: req.DomainReasons,
	}
}

// unitRequestFromPayload decodes a held profile write and validates it by the rules a direct write
// is judged by. A message is why it no longer validates.
func unitRequestFromPayload(raw json.RawMessage) (governanceUnitRequest, string) {
	var req governanceUnitRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return governanceUnitRequest{}, "invalid JSON body: " + err.Error()
	}
	req, msg := finishGovernanceUnitRequest(req)
	if msg != "" {
		return governanceUnitRequest{}, msg
	}
	if msg := req.parseComposition(); msg != "" {
		return governanceUnitRequest{}, msg
	}
	return req, ""
}

// heldUnitWrite is what a profile build proved before it was abandoned: every profile as the
// transaction read them, the row it would have stored and what that composes to.
type heldUnitWrite struct {
	all  []types.GovernanceUnit
	row  types.GovernanceUnit
	res  *ResolvedUnit
	keep mountKeep
	// review is what the exemption found (unitWriteVerdict), stored with the held change.
	review *changeReview
}

// unitWriteExempt reports whether a human's profile update applies without a second human. Only an UPDATE of an
// existing profile can be exempt, and only by one of three proofs:
//
//   - metadata only: every stored field but the name equals the current row (base, overlay, overlay limits);
//   - narrowing: the new effective profile is Leq the current effective one (composer.Leq, which carries the full
//     git_pat dominance contract), and its member CPU and memory cap is no higher (memberCapOf);
//   - envelope: a unit admin's edit strictly inside an envelope, within its root's walls (envelopeExempt).
//
// A re-parent that takes the unit out from under a lock its old parents hold is held too (reparentDropsLocks),
// whichever proof would otherwise admit it; so is a rename that can change which profile a person is given
// (renameMaySelect). A write that changes the contact is held even when Leq holds: a contact is who a refused person
// is told to ask, and nothing proves a new one is not a redirect. Nothing else is exempt.
func (s *Server) unitWriteExempt(ctx context.Context, all []types.GovernanceUnit, p types.GovernanceUnit, res *ResolvedUnit) bool {
	exempt, _ := s.unitWriteVerdict(ctx, all, p, res)
	return exempt
}

// renameMaySelect reports whether renaming profile id could change which profile a person resolves
// to. The resolver breaks a tie between two GROUP assignments of equal priority by profile name
// (store's subjectPrecedence), and a person may be in any two groups, so a rename can move the tie
// whenever a group assignment of id shares its priority with a group assignment of another profile.
// The other tiers hold at most one matching row per person. It does not try to tell whether this
// rename actually reorders the pair: the database's collation decides that order, not Go's. A list
// that cannot be read answers true, so the write is held.
func (s *Server) renameMaySelect(ctx context.Context, id uuid.UUID) bool {
	all, err := governanceMembershipsFor(ctx, s)
	if err != nil {
		return true
	}
	for _, a := range all {
		if a.SubjectType != types.CapabilitySubjectGroup || a.UnitID != id {
			continue
		}
		if slices.ContainsFunc(all, func(b types.GovernanceMembership) bool {
			return b.SubjectType == types.CapabilitySubjectGroup && b.UnitID != id && b.Priority == a.Priority
		}) {
			return true
		}
	}
	return false
}

// unitContactAfter is the contact the row holds once p is written over cur.
func unitContactAfter(cur, p types.GovernanceUnit) *policyref.Contact {
	if p.ContactSet {
		return p.Contact
	}
	return cur.Contact
}

// nonZeroContact is c, or nil for an empty contact (the store keeps an empty one as none).
func nonZeroContact(c *policyref.Contact) *policyref.Contact {
	if c == nil || c.IsZero() {
		return nil
	}
	return c
}

// unitDiffStored is the stored fields of a profile the reviewer compares, without its identity or
// provenance (which do not change what the profile permits).
type unitDiffStored struct {
	Name          string                 `json:"name"`
	Mode          string                 `json:"mode,omitempty"`
	Ceiling       types.RunPolicySpec    `json:"ceiling"`
	Limits        types.GovernanceLimits `json:"limits"`
	Contact       *policyref.Contact     `json:"contact,omitempty"`
	ParentID      *uuid.UUID             `json:"parent_id,omitempty"`
	Overlay       *types.CeilingOverlay  `json:"overlay,omitempty"`
	OverlayLimits *types.LimitsOverlay   `json:"overlay_limits,omitempty"`
	LockedKnobs   []string               `json:"locked_knobs,omitempty"`
	DomainReasons map[string]string      `json:"domain_reasons,omitempty"`
}

// unitDiffView is a profile as the reviewer reads it: the stored fields and what composing them
// gives. Every ceiling in it passes the read-redaction every other read of a ceiling does.
type unitDiffView struct {
	unitDiffStored
	Effective *governanceEffective `json:"effective,omitempty"`
}

// tier is the lowest tier that may read the change (holdUnitWrite): a change that sets a host path
// is decided by super admins only, so it is rendered whole; any other is rendered for a security admin.
func newUnitDiffView(row types.GovernanceUnit, res *ResolvedUnit, tier specReadTier) *unitDiffView {
	v := &unitDiffView{unitDiffStored: unitDiffStored{
		Name: row.Name, Mode: cmp.Or(row.Mode, types.UnitModeOwnWalls), Ceiling: redactSpecForRead(row.Ceiling, tier), Limits: row.Limits,
		Contact: nonZeroContact(row.Contact), ParentID: row.ParentID,
		Overlay: redactOverlayForRead(row.Overlay, tier), OverlayLimits: row.OverlayLimits, LockedKnobs: row.LockedKnobs,
		DomainReasons: row.DomainReasons,
	}}
	if res != nil {
		v.Effective = &governanceEffective{
			Ceiling: redactSpecForRead(res.Ceiling, tier), Limits: res.Limits, Warnings: res.AdminWarnings,
		}
	}
	return v
}

// redactOverlayForRead is redactSpecForRead for an overlay, on a copy: a raw llm_inspection secret
// value is replaced by a count, below the super admin tier each workspace mount's host path is
// withheld, and at the member tier (a unit admin's read) redactOverlayForUser applies.
func redactOverlayForRead(o *types.CeilingOverlay, tier specReadTier) *types.CeilingOverlay {
	if tier == specReadMember {
		o = redactOverlayForUser(o)
	}
	withhold := tier != specReadFull && o != nil && o.WorkspaceMounts != nil && len(*o.WorkspaceMounts) > 0
	if !withhold && (o == nil || o.LLMInspection == nil || len(o.LLMInspection.WorkspaceSecretValues) == 0) {
		return o
	}
	cp := *o
	if withhold {
		mounts := withholdMounts(*o.WorkspaceMounts)
		cp.WorkspaceMounts = &mounts
	}
	if o.LLMInspection != nil && len(o.LLMInspection.WorkspaceSecretValues) > 0 {
		li := *o.LLMInspection
		li.WorkspaceSecretValues = []string{fmt.Sprintf("<%d value(s) redacted>", len(li.WorkspaceSecretValues))}
		cp.LLMInspection = &li
	}
	return &cp
}

// redactOverlayForUser is redactSpecForUser for an overlay's eligible grants and llm_inspection, on a
// copy: the secret refs on the grants and llm_inspection.workspace_secret_names are hidden as a
// member-tier ceiling hides them.
func redactOverlayForUser(o *types.CeilingOverlay) *types.CeilingOverlay {
	if o == nil || (o.EligibleGrants == nil && o.LLMInspection == nil) {
		return o
	}
	cp := *o
	spec := types.RunPolicySpec{LLMInspection: o.LLMInspection}
	if o.EligibleGrants != nil {
		spec.EligibleGrants = *o.EligibleGrants
	}
	spec = redactSpecForUser(spec)
	if o.EligibleGrants != nil {
		grants := spec.EligibleGrants
		cp.EligibleGrants = &grants
	}
	cp.LLMInspection = spec.LLMInspection
	return &cp
}

// resolveForDiff is what the profile id composes to in all, or nil when it does not compose.
func (s *Server) resolveForDiff(all []types.GovernanceUnit, id uuid.UUID) *ResolvedUnit {
	chain, err := chainFromRows(unitsByID(all), id, store.MaxUnitDepthCap)
	if err != nil {
		return nil
	}
	res, err := s.composeChain(chain)
	if err != nil {
		return nil
	}
	return res
}

// unitBaseState is the profile graph as a change to profile id depends on it: the row itself (nil
// when absent) and the chain of bases above base. An approval that finds either changed refuses as
// stale, so the profile the reviewer saw, and what it composes on, is what is written. With no base
// (a fold into a standalone ceiling), the chain is the stored row's own: the fold keeps the mounts
// that chain resolves to (storedCeilingMounts), so a change there makes the held fold stale too.
func unitBaseState(all []types.GovernanceUnit, id uuid.UUID, base *uuid.UUID) any {
	byID := unitsByID(all)
	state := map[string]any{"self": nil}
	row, ok := byID[id]
	if ok {
		state["self"] = row
	}
	if base == nil {
		base = row.ParentID
	}
	state["bases"] = unitChainAbove(byID, id, base)
	// A move also depends on the chain it leaves: the approver's before view resolves under the stored
	// parent, so a limit that chain gains while the move waits makes the held move stale. Absent for every
	// change that keeps its parent, so those keep the hash they were proposed with.
	if ok && !sameJSON(row.ParentID, base) {
		state["stored_bases"] = unitChainAbove(byID, id, row.ParentID)
	}
	return state
}

// unitChainAbove is the rows from `from` up the parents, stopping at a cycle through id, a missing row or
// the depth cap.
func unitChainAbove(byID map[uuid.UUID]types.GovernanceUnit, id uuid.UUID, from *uuid.UUID) []types.GovernanceUnit {
	bases := []types.GovernanceUnit{}
	seen := map[uuid.UUID]bool{id: true}
	for cur := from; cur != nil && !seen[*cur] && len(bases) <= store.MaxUnitDepthCap; {
		row, ok := byID[*cur]
		if !ok {
			break
		}
		seen[*cur] = true
		bases = append(bases, row)
		cur = row.ParentID
	}
	return bases
}

// holdUnitWrite stores a profile create or update that build accepted as a pending change.
func (s *Server) holdUnitWrite(w http.ResponseWriter, r *http.Request, id uuid.UUID, req governanceUnitRequest, h heldUnitWrite) {
	cur, exists := unitsByID(h.all)[id]
	row := h.row
	op := "create"
	// Rendered for the lowest tier that may read the change: whole only when it sets a host path,
	// which only a super admin decides.
	tier := specReadSecurity
	if h.keep.setsHostPath {
		tier = specReadFull
	}
	var before *unitDiffView
	if exists {
		op = "update"
		before = newUnitDiffView(cur, s.resolveForDiff(h.all, id), tier)
		row.Contact = unitContactAfter(cur, h.row)
	}
	after := newUnitDiffView(row, h.res, tier)
	p := govProposal{
		kind: govKindUnit, op: op, key: id.String(), payload: heldProfilePayload(req, h.keep),
		after: after, baseState: unitBaseState(h.all, id, h.row.ParentID), review: s.unitReviewRisk(r.Context(), h.all, id, h.review, h.res),
	}
	if exists && cur.Name != row.Name {
		shift, err := s.renameShift(r.Context(), id, row.Name)
		if errors.Is(err, store.ErrConflict) {
			writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitNameConflict,
				fmt.Sprintf("a governance profile named %q already exists", req.Name))
			return
		}
		if err != nil {
			writeServerError(w, r, "hold governance profile", err)
			return
		}
		p.shift = shift
	}
	var beforeStored *unitDiffStored
	if before != nil {
		p.before, beforeStored = before, &before.unitDiffStored
	}
	p.changed = changedPaths(beforeStored, after.unitDiffStored)
	// The notes a direct write returns as warnings (writeGovernanceUnit), kept with the change so the
	// proposer and the approver read what the person who saved it directly would have.
	if !row.Composed() {
		p.notes = governanceOmissionWarnings(row.Ceiling, s.cfg.DefaultPolicy, row.Limits)
	}
	p.notes = append(p.notes, h.res.AdminWarnings...)
	if posture := s.rubricPostureAdvisory(r.Context(), h.res); posture != "" {
		p.notes = append(p.notes, posture)
	}
	p.notes = append(p.notes, s.governanceADOCeilingWarnings(r.Context(), h.res)...)
	s.proposeGovernanceChange(w, r, p)
}

// renameShift is renameShiftQ for a held rename of unit id to name, read under the graph lock on a
// rolled-back transaction once the write's own has ended. A snapshot that moves on before the decision
// fails safe: the decision reads it again (applyUnitChange) and answers stale.
func (s *Server) renameShift(ctx context.Context, id uuid.UUID, name string) (shift legacyShift, err error) {
	err = s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) error {
		if err := store.LockGovernanceGraph(ctx, q); err != nil {
			return err
		}
		shift, err = renameShiftQ(ctx, q, id, name)
		return err
	})
	return shift, err
}

// holdUnitDelete stores a profile delete as a pending change, after a dry run of the delete has
// shown the store would accept it (so the refusals are the direct delete's own). A prune's under is
// checked on the same locked read; the base then holds the unit's chain, so a later move makes the
// change stale.
func (s *Server) holdUnitDelete(w http.ResponseWriter, r *http.Request, id uuid.UUID, under *uuid.UUID) {
	ctx := r.Context()
	var all []types.GovernanceUnit
	err := s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) error {
		if err := store.LockGovernanceGraph(ctx, q); err != nil {
			return err
		}
		var err error
		if all, err = store.ListGovernanceUnitsQ(ctx, q); err != nil {
			return err
		}
		if err := s.requireUnderQ(ctx, q, under, id); err != nil {
			return err
		}
		return store.DeleteGovernanceUnitQ(ctx, q, id)
	})
	if answerNotUnder(w, err) || s.writeUnitDeleteError(w, r, err) {
		return
	}
	cur := unitsByID(all)[id]
	before := newUnitDiffView(cur, s.resolveForDiff(all, id), specReadSecurity)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindUnit, op: "delete", key: id.String(), payload: map[string]any{"id": id},
		before: before, changed: changedPaths(before.unitDiffStored, nil),
		baseState: unitBaseState(all, id, cur.ParentID),
	})
}

// applyUnitChange applies a held profile change inside the decision transaction.
func applyUnitChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	id, err := uuid.Parse(ch.TargetKey)
	if err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: target key %q is not a profile id", ch.ID, ch.TargetKey)
	}
	if refusal := defaultUnitWriteRefusal(id); refusal != nil {
		return govApplied{}, refusal
	}
	if ch.Op == "delete" {
		return applyUnitDelete(ctx, q, ch, id)
	}
	req, msg := unitRequestFromPayload(ch.Payload)
	if msg != "" {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonGovernanceUnitRequestInvalid, "%s", msg)
	}
	if msg := s.unitRequiredSignersRefusal(ctx, q, req); msg != "" {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonGovernanceUnitRequestInvalid, "%s", msg)
	}
	var effective *ResolvedUnit
	var reasonsBefore map[string]string
	saved, err := store.WriteGovernanceUnitQ(ctx, q, id, func(all []types.GovernanceUnit, _ []types.GovernanceMembership) (types.GovernanceUnit, error) {
		reasonsBefore = unitsByID(all)[id].DomainReasons
		base, _, _ := composedFrom(all, id, req.comp)
		if computeETag(unitBaseState(all, id, base)) != ch.BaseHash {
			return types.GovernanceUnit{}, store.ErrGovernanceChangeStale
		}
		if _, exists := unitsByID(all)[id]; !exists {
			if err := unitIDReuseRefusal(ctx, q, id, ch.ID); err != nil {
				return types.GovernanceUnit{}, err
			}
		}
		limit, err := unitDepthLimitQ(ctx, q) // on the transaction, under the graph lock
		if err != nil {
			return types.GovernanceUnit{}, err
		}
		b, err := s.boundaryQ(ctx, q)
		if err != nil {
			return types.GovernanceUnit{}, err
		}
		p, res, _, err := s.buildGovernanceUnit(ch.ProposedBy, s.isOperator(ctx), id, req, all, b, limit)
		err = s.checkDeciderLockWrite(ctx, q, err, p, all)
		effective = res
		if err != nil {
			return p, err
		}
		// A rename's legacy shift as it stands now (H3): what the change was held and scoped with.
		shift, err := unitRenameShiftQ(ctx, q, all, id, p.Name)
		if err != nil {
			return p, err
		}
		return p, heldShiftStale(ch, shift)
	})
	var tier *mountTierRefusal
	if errors.As(err, &tier) {
		return govApplied{}, &govRefusal{why: "mount source tier", write: func(w http.ResponseWriter, r *http.Request) {
			s.refuse(w, r, tier.decision())
		}}
	}
	if errors.Is(err, store.ErrConflict) {
		return govApplied{}, writeRefusal(http.StatusConflict, reasonGovernanceUnitNameConflict,
			"a governance profile named %q already exists", req.Name)
	}
	if err != nil {
		return govApplied{}, err
	}
	data := unitWriteAuditData(saved, effective)
	addDomainReasonsAudit(data, reasonsBefore, saved.DomainReasons)
	return govApplied{action: "governance.unit.write", target: saved.ID.String(), data: data}, nil
}

func applyUnitDelete(ctx context.Context, q store.Querier, ch types.GovernanceChange, id uuid.UUID) (govApplied, error) {
	if err := store.LockGovernanceGraph(ctx, q); err != nil {
		return govApplied{}, err
	}
	all, err := store.ListGovernanceUnitsQ(ctx, q)
	if err != nil {
		return govApplied{}, err
	}
	var base *uuid.UUID
	if cur, ok := unitsByID(all)[id]; ok {
		base = cur.ParentID
	}
	if computeETag(unitBaseState(all, id, base)) != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	err = store.DeleteGovernanceUnitQ(ctx, q, id)
	var children *store.ErrProfileHasChildren
	var pinned *store.ErrUnitPinned
	var live *store.ErrUnitHasLiveRuns
	switch {
	case errors.Is(err, store.ErrNotFound):
		return govApplied{}, writeRefusal(http.StatusNotFound, reasonGovernanceUnitNotFoundByID, "governance profile not found")
	case errors.As(err, &live):
		return govApplied{}, writeRefusal(http.StatusConflict, reasonGovernanceUnitHasLiveRuns, "%s", unitLiveRunsMsg(live))
	case errors.As(err, &pinned):
		return govApplied{}, writeRefusal(http.StatusConflict, reasonGovernanceUnitInUse, "%s", unitPinnedMsg(pinned))
	case errors.As(err, &children):
		return govApplied{}, writeRefusal(http.StatusConflict, reasonGovernanceUnitInUse,
			"this governance profile is the base of %s — delete or re-base them first", strings.Join(children.Names, ", "))
	case errors.Is(err, store.ErrConflict):
		return govApplied{}, writeRefusal(http.StatusConflict, reasonGovernanceUnitInUse,
			"this governance profile is still assigned — delete its assignments first")
	case err != nil:
		return govApplied{}, err
	}
	return govApplied{action: "governance.unit.delete", target: id.String()}, nil
}

// ── governance assignments ───────────────────────────────────────────────────

// membershipKey is a membership's natural key as target_key: the unit id, a colon, the subject type,
// a colon, the subject. Neither a unit id nor a subject type contains a colon, so the first two split
// the three.
func membershipKey(unitID uuid.UUID, subjectType types.CapabilitySubjectType, subject string) string {
	return unitID.String() + ":" + string(subjectType) + ":" + subject
}

// splitMembershipKey is membershipKey's inverse; false for a key of any other shape, including the
// (subject_type, subject) keys held before the unit-tree migration.
func splitMembershipKey(key string) (unitID uuid.UUID, subjectType, subject string, ok bool) {
	unit, rest, ok := strings.Cut(key, ":")
	if !ok {
		return uuid.Nil, "", "", false
	}
	id, err := uuid.Parse(unit)
	if err != nil {
		return uuid.Nil, "", "", false
	}
	subjectType, subject, ok = strings.Cut(rest, ":")
	return id, subjectType, subject, ok
}

// membershipWriteAuditData is the governance.membership.write row's data, shared by a direct write
// and an approved one.
func membershipWriteAuditData(saved types.GovernanceMembership) map[string]any {
	return map[string]any{
		"subject_type": saved.SubjectType,
		"subject":      saved.Subject,
		"unit_id":      saved.UnitID,
		"priority":     saved.Priority,
		"home":         saved.Home,
	}
}

// readDeleteAudit reads, with the readers a held delete uses, the row a direct delete is about to
// remove and returns the fields its audit row carries: the delete alone would name only an id.
func (s *Server) readDeleteAudit(ctx context.Context, read func(q store.Querier) (map[string]any, error)) (data map[string]any, err error) {
	err = s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) (err error) {
		data, err = read(q)
		return err
	})
	return data, err
}

type membershipUnitView struct {
	ID      uuid.UUID              `json:"id"`
	Name    string                 `json:"name"`
	Ceiling types.RunPolicySpec    `json:"ceiling"`
	Limits  types.GovernanceLimits `json:"limits"`
	Error   string                 `json:"error,omitempty"`
}

// membershipDiffView is an assignment as the reviewer reads it, with the profile it points at as that
// profile stood at proposal: what the assignment grants is that profile's content, not its name.
type membershipDiffView struct {
	SubjectType types.CapabilitySubjectType `json:"subject_type"`
	Subject     string                      `json:"subject"`
	UnitID      uuid.UUID                   `json:"unit_id"`
	Priority    int                         `json:"priority"`
	Unit        *membershipUnitView         `json:"unit,omitempty"`
}

// newMembershipDiffView renders a with the profile chain (leaf first) it points at. The profile's
// ceiling and limits are its EFFECTIVE ones, and the ceiling passes a security admin's read-redaction
// (an assignment sets no host path, so a security admin may decide it).
func (s *Server) newMembershipDiffView(a types.GovernanceMembership, chain []types.GovernanceUnit) *membershipDiffView {
	v := &membershipDiffView{SubjectType: a.SubjectType, Subject: a.Subject, UnitID: a.UnitID, Priority: a.Priority}
	if len(chain) == 0 {
		return v
	}
	pv := &membershipUnitView{ID: chain[0].ID, Name: chain[0].Name}
	res, err := s.composeChain(chain)
	if err != nil {
		pv.Ceiling, pv.Limits, pv.Error = redactSpecForRead(chain[0].Ceiling, specReadSecurity), chain[0].Limits, adminResolveError(err)
	} else {
		pv.Ceiling, pv.Limits = redactSpecForRead(res.Ceiling, specReadSecurity), res.Limits
	}
	v.Unit = pv
	return v
}

// unitChainQ reads profile id and the bases above it, leaf first, stopping at a missing profile or
// a repeat. forUpdate locks each row for the transaction.
func unitChainQ(ctx context.Context, q store.Querier, id uuid.UUID, forUpdate bool) ([]types.GovernanceUnit, error) {
	chain := []types.GovernanceUnit{}
	seen := map[uuid.UUID]bool{}
	for cur := &id; cur != nil && *cur != uuid.Nil && !seen[*cur] && len(chain) <= store.MaxUnitDepthCap; {
		row, err := store.GetGovernanceUnitQ(ctx, q, *cur, forUpdate)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		seen[*cur] = true
		chain = append(chain, row)
		cur = row.ParentID
	}
	return chain, nil
}

// membershipState is the target of an assignment change as it stands: the assignment at its natural
// key (nil when none) and the profile chain it points at (profileID, or the stored row's when
// profileID is nil).
type membershipState struct {
	current *types.GovernanceMembership
	chain   []types.GovernanceUnit
}

// state is what a change's base_hash is computed over. It covers the assignment row AND the profile it
// references, so a rename or a ceiling change to that profile after proposal makes the change stale.
// A proposal and its approval compute one and the same thing.
func (st membershipState) state() any {
	var cur any
	if st.current != nil {
		cur = *st.current
	}
	return map[string]any{"membership": cur, "unit_chain": st.chain}
}

func (st membershipState) hash() string { return computeETag(st.state()) }

// readMembershipState reads the membership at (unitID, subjectType, subject) and the chain of unitID.
func readMembershipState(ctx context.Context, q store.Querier, unitID uuid.UUID, subjectType, subject string, forUpdate bool) (membershipState, error) {
	var st membershipState
	row, err := store.GetGovernanceMembershipByKeyQ(ctx, q, unitID, subjectType, subject, forUpdate)
	switch {
	case err == nil:
		st.current = &row
	case !errors.Is(err, store.ErrNotFound):
		return st, err
	}
	if st.chain, err = unitChainQ(ctx, q, unitID, forUpdate); err != nil {
		return st, err
	}
	return st, nil
}

// holdMembershipUpsert stores a validated assignment upsert as a pending change, after a dry run of
// the upsert has shown the store would accept it (an unknown profile is the direct write's own 404).
func (s *Server) holdMembershipUpsert(w http.ResponseWriter, r *http.Request, a types.GovernanceMembership, belongsBy []uuid.UUID) {
	ctx := r.Context()
	var st membershipState
	var beforeChain []types.GovernanceUnit
	var shift legacyShift
	err := s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) error {
		var err error
		if st, err = readMembershipState(ctx, q, a.UnitID, string(a.SubjectType), a.Subject, false); err != nil {
			return err
		}
		beforeChain = st.chain
		if shift, err = upsertShiftQ(ctx, q, st.current, a); err != nil {
			return err
		}
		_, err = store.UpsertGovernanceMembershipQ(ctx, q, a)
		return err
	})
	if notFoundIf(w, err, "governance profile", reasonGovernanceUnitNotFoundByID) || unknownUserTypeIf(w, err) {
		return
	}
	if err != nil {
		writeServerError(w, r, "hold governance assignment", err)
		return
	}
	after := s.newMembershipDiffView(a, st.chain)
	p := govProposal{
		kind: govKindMembership, op: "upsert", key: membershipKey(a.UnitID, a.SubjectType, a.Subject),
		payload:   governanceMembershipRequest{SubjectType: a.SubjectType, Subject: a.Subject, UnitID: a.UnitID, Priority: a.Priority, Home: a.Home},
		after:     after,
		baseState: st.state(),
		belongsBy: belongsBy,
		shift:     shift,
	}
	var before *membershipDiffView
	if st.current != nil {
		before = s.newMembershipDiffView(*st.current, beforeChain)
		p.before = before
	}
	p.changed = changedPaths(before, after)
	s.proposeGovernanceChange(w, r, p)
}

// heldBelongsStale answers stale when held change ch, a membership add or delete admitted for a unit
// admin because its subject already belonged in their units (membershipAddInScope) or kept another
// membership there (deleteMembershipInScope), finds no membership of the subject other than except in
// a unit that now lies at or below one of the granted units it recorded (governingRoots), read on the
// decision's transaction under its graph and key locks. The base covers only the target row and its
// unit chain, so the membership that admitted the change may since have gone, or its unit moved out
// from under them. Any such membership lets it apply, not only the one that admitted it. A change
// that records none, a security caller's, is not rechecked.
func heldBelongsStale(ctx context.Context, q store.Querier, ch types.GovernanceChange, st types.CapabilitySubjectType, subject string, except uuid.UUID) error {
	var held governanceDiffBody
	if err := json.Unmarshal(ch.Diff, &held); err != nil {
		return fmt.Errorf("governance change %s: diff: %w", ch.ID, err)
	}
	if len(held.BelongsBy) == 0 {
		return nil
	}
	all, err := store.ListGovernanceUnitsQ(ctx, q)
	if err != nil {
		return err
	}
	ms, err := store.ListGovernanceMembershipsQ(ctx, q)
	if err != nil {
		return err
	}
	units, err := subjectUnitsInScope(ms, st, subject, except, func(u uuid.UUID) (bool, error) {
		return len(rootsOver(all, []uuid.UUID{u}, held.BelongsBy)) > 0, nil
	})
	if err != nil {
		return err
	}
	if len(units) == 0 {
		return store.ErrGovernanceChangeStale
	}
	return nil
}

// holdMembershipDelete stores an assignment delete as a pending change. keepsIn is, for a unit admin's
// delete, the units they are granted that the subject keeps another membership below (heldBelongsStale).
// A prune's under is checked on the unit chain the base is computed from, so a later move makes the
// change stale.
func (s *Server) holdMembershipDelete(w http.ResponseWriter, r *http.Request, id uuid.UUID, keepsIn []uuid.UUID, under *uuid.UUID) {
	ctx := r.Context()
	var st membershipState
	var activates []unitActivation
	err := s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) error {
		row, err := store.GetGovernanceMembershipQ(ctx, q, id, false)
		if err != nil {
			return err
		}
		if st, err = readMembershipState(ctx, q, row.UnitID, string(row.SubjectType), row.Subject, false); err != nil {
			return err
		}
		if err := s.requireUnderChainQ(ctx, q, under, st.chain); err != nil {
			return err
		}
		activates, err = deleteActivationsQ(ctx, q, row)
		return err
	})
	if answerNotUnder(w, err) || notFoundIf(w, err, "governance assignment", reasonGovernanceMembershipNotFound) {
		return
	}
	if err != nil || st.current == nil {
		writeServerError(w, r, "hold governance assignment delete", errors.Join(err, errors.New("assignment vanished")))
		return
	}
	before := s.newMembershipDiffView(*st.current, st.chain)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindMembership, op: "delete", key: membershipKey(st.current.UnitID, st.current.SubjectType, st.current.Subject),
		payload: map[string]any{"id": id}, before: before, changed: changedPaths(before, nil),
		baseState: st.state(), shift: legacyShift{activates: activates}, belongsBy: keepsIn,
	})
}

// applyMembershipDelete is applyMembershipChange's delete, under its graph and key locks: the base, the
// memberships that admitted a unit admin's delete (heldBelongsStale) and a legacy row's shift (H3) as
// they stand now, then the delete.
func applyMembershipDelete(ctx context.Context, q store.Querier, ch types.GovernanceChange, unitID uuid.UUID, subjectType, subject string) (govApplied, error) {
	var p struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(ch.Payload, &p); err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: payload: %w", ch.ID, err)
	}
	st, err := readMembershipState(ctx, q, unitID, subjectType, subject, true)
	if err != nil {
		return govApplied{}, err
	}
	if st.hash() != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	if err := heldBelongsStale(ctx, q, ch, types.CapabilitySubjectType(subjectType), subject, p.ID); err != nil {
		return govApplied{}, err
	}
	if st.current != nil && st.current.Legacy {
		activates, err := deleteActivationsQ(ctx, q, *st.current)
		if err == nil {
			err = heldShiftStale(ch, legacyShift{activates: activates})
		}
		if err != nil {
			return govApplied{}, err
		}
	}
	if err := store.DeleteGovernanceMembershipQ(ctx, q, p.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return govApplied{}, writeRefusal(http.StatusNotFound, reasonGovernanceMembershipNotFound, "governance assignment not found")
		}
		return govApplied{}, err
	}
	return govApplied{action: "governance.membership.delete", target: p.ID.String()}, nil
}

// applyMembershipChange applies a held assignment change inside the decision transaction. It takes
// the profile-graph lock first (the order a profile delete takes its own locks in, so the two cannot
// deadlock on the assignment rows a delete's foreign-key check wants), then the key lock, then reads
// the assignment and the profile it references FOR UPDATE.
func applyMembershipChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	unitID, subjectType, subject, ok := splitMembershipKey(ch.TargetKey)
	if !ok {
		// A change held before the unit-tree migration keyed one assignment per subject; what its reviewer
		// saw no longer exists in that shape, so it is stale, as a changed base is.
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	if err := store.LockGovernanceGraph(ctx, q); err != nil {
		return govApplied{}, err
	}
	if err := store.LockGovernanceMembershipKey(ctx, q, subjectType, subject); err != nil {
		return govApplied{}, err
	}
	if ch.Op == "move" || ch.Op == "promote" {
		return applyMembershipTreeChange(ctx, q, ch)
	}
	if ch.Op == "delete" {
		return applyMembershipDelete(ctx, q, ch, unitID, subjectType, subject)
	}
	var req governanceMembershipRequest
	dec := json.NewDecoder(bytes.NewReader(ch.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonGovernanceMembershipInvalid, "invalid assignment: %v", err)
	}
	a := types.GovernanceMembership{SubjectType: req.SubjectType, Subject: req.Subject, UnitID: req.UnitID, Priority: req.Priority, Home: req.Home}
	if err := validateGovernanceMembership(&a); err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonGovernanceMembershipInvalid, "invalid assignment: %v", err)
	}
	if err := defaultMembershipRefusal(a.UnitID, defaultTakesNoMembershipsMsg); err != nil {
		return govApplied{}, err
	}
	if err := s.checkUserTypeSubject(ctx, q, a.SubjectType, a.Subject); err != nil {
		return govApplied{}, err
	}
	if a.UnitID != unitID || string(a.SubjectType) != subjectType || a.Subject != subject {
		return govApplied{}, fmt.Errorf("governance change %s: the payload names another membership than its target key", ch.ID)
	}
	st, err := readMembershipState(ctx, q, unitID, subjectType, subject, true)
	if err != nil {
		return govApplied{}, err
	}
	if st.hash() != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	if err := heldBelongsStale(ctx, q, ch, a.SubjectType, a.Subject, uuid.Nil); err != nil {
		return govApplied{}, err
	}
	a.ID = uuid.New()
	a.CreatedBy = ch.ProposedBy
	shift, err := upsertShiftQ(ctx, q, st.current, a) // under the graph and key locks taken above
	if err == nil {
		err = heldShiftStale(ch, shift)
	}
	if err != nil {
		return govApplied{}, err
	}
	saved, err := store.UpsertGovernanceMembershipQ(ctx, q, a)
	if errors.Is(err, store.ErrNotFound) {
		return govApplied{}, writeRefusal(http.StatusNotFound, reasonGovernanceUnitNotFoundByID, "governance profile not found")
	}
	if err != nil {
		return govApplied{}, err
	}
	return govApplied{action: "governance.membership.write", target: saved.ID.String(), data: membershipWriteAuditData(saved)}, nil
}

// checkUserTypeSubject is userTypeSubjectExists for a replayed write: the refusal as an error.
func (s *Server) checkUserTypeSubject(ctx context.Context, q store.Querier, subjectType types.CapabilitySubjectType, subject string) error {
	if subjectType != types.CapabilitySubjectUserType || subject == types.UserTypeStandard {
		return nil
	}
	_, err := store.GetUserTypeQ(ctx, q, subject, true)
	if errors.Is(err, store.ErrNotFound) {
		return writeRefusal(http.StatusBadRequest, reasonAccessUnknownUserType, "%s", accessUnknownUserType(subject))
	}
	return err
}

// membershipsSnapshotKey carries the governance assignments a profile write's transaction read under
// the graph lock, which every assignment write takes too: the exemption proof judges a rename on the
// assignments the write commits beside.
type membershipsSnapshotKey struct{}

// withGovernanceMemberships carries all for a later renameMaySelect on the returned context.
func withGovernanceMemberships(ctx context.Context, all []types.GovernanceMembership) context.Context {
	return context.WithValue(ctx, membershipsSnapshotKey{}, all)
}

// governanceMembershipsFor is the snapshot withGovernanceMemberships carries, or a fresh read.
func governanceMembershipsFor(ctx context.Context, s *Server) ([]types.GovernanceMembership, error) {
	if all, ok := ctx.Value(membershipsSnapshotKey{}).([]types.GovernanceMembership); ok {
		return all, nil
	}
	return s.cfg.Store.ListGovernanceMemberships(ctx)
}
