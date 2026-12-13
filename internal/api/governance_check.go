// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// POST /governance/check: which unit binds a principal carrying some claims.
package api

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// POST /governance/check

// maxGovernancePreviewClaims bounds ONE preview's claim lists. The body cap
// (decodeStrict's maxJSONBody) already bounds the request, but a 1 MiB body of
// one-character claims is ~250k array elements handed to `= ANY($1::text[])`
// and to the dedupe below — so the list gets its own ceiling, well past the few
// dozen claims a real token carries.
const maxGovernancePreviewClaims = 256

// governancePreviewRequest is POST /governance/check's body: the same two
// claim lists ListMembershipsFor takes, so nothing is derived or re-ordered.
//
// The console's preview box is one kind-less claims field, so a pasted line
// may be a subject, an email or a group and the wire cannot tell. The console
// sends every typed claim in both lists and this endpoint offers each to both
// tiers as given; matched_tier says which row won, as POST /access/preview does.
//
// The endpoint never inspects a claim's shape (no "@ means email" rule): that
// would be a second opinion about identity beside the resolver's. Within the
// user tier the caller's order is the precedence (array_position), so the
// console sends user_subjects in capabilitySubjects order, subject before email.
type governancePreviewRequest struct {
	UserSubjects []string `json:"user_subjects,omitempty"`
	Groups       []string `json:"groups,omitempty"`
	// UserType is the previewed person's type id; "" previews no type tier.
	UserType string `json:"user_type,omitempty"`
	// RunIn names one of the person's units (by id or exact name) to answer effective for, as POST
	// /runs' run_in does; "" answers it for the home context.
	RunIn string `json:"run_in,omitempty"`
}

// governancePreviewResponse names the profile that would bind a principal
// presenting those claims, and the TIER of the assignment that won.
//
// Every field is omitempty, so "no assignment matched" names no unit (the
// check adds contexts, dormant and effective to every answer). That follows
// defaultPolicyResponse.GovernanceUnitName: an absent key already decodes as
// "no profile" in the TS mirror, while "" would need special-casing there.
//
// ProfileID uses `omitzero`, not `omitempty`: uuid.UUID is an array type that
// omitempty never elides, so the nil uuid would ship as "00000000-..." on
// exactly the answer that has no profile.
type governancePreviewResponse struct {
	UnitID      uuid.UUID                   `json:"unit_id,omitzero"`
	UnitName    string                      `json:"unit_name,omitempty"`
	MatchedTier types.CapabilitySubjectType `json:"matched_tier,omitempty"`
}

// handleGovernanceCheck answers "which unit would bind a principal carrying
// these claims, with no unit asked for" by making the identical selectContext
// call effectiveCeiling makes on the enforcement path. securityOps (routes.go).
// That single call is the point: the ranking (tier, sub-over-email, priority
// DESC, name ASC) must exist once, as the indexed read in
// internal/store/governance.go, with no ORDER BY in Go or TS. A preview that
// drifts from enforcement is confidently wrong when an admin judges a ceiling.
//
// Not audited, as handleDirectorySearch: it changes nothing, and a row per
// keystroke would bury the append-only log. ErrNotFound is a result (no unit
// named); only a real store failure is a 500, so a hiccup never reads as
// "no assignment matches".
func (s *Server) handleGovernanceCheck(w http.ResponseWriter, r *http.Request) {
	var req governancePreviewRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	users, msg := normalizeGovernancePreviewClaims(req.UserSubjects, "user_subjects")
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernancePreviewClaimsInvalid, msg)
		return
	}
	groups, msg := normalizeGovernancePreviewGroups(req.Groups)
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernancePreviewClaimsInvalid, msg)
		return
	}
	q := contextQuery{users: users, groups: groups, userType: strings.TrimSpace(req.UserType)}
	var scope map[uuid.UUID]bool // a unit admin's: the units of the person's memberships they govern
	if s.isUnitAdminCaller(r.Context()) {
		var ok bool
		if scope, ok = s.checkScope(w, r, q); !ok {
			return
		}
	}
	pick, err := s.selectContext(r.Context(), q, contextChoice{})
	if err != nil {
		writeServerError(w, r, "resolve governance profile", err)
		return
	}
	var resp governanceCheckResponse
	if !pick.isDefault() && pick.row != nil {
		resp.governancePreviewResponse = governancePreviewResponse{
			UnitID: pick.unit.ID, UnitName: pick.unit.Name, MatchedTier: pick.row.Membership.SubjectType,
		}
	}
	if resp.Contexts, resp.Dormant, err = s.checkContexts(r.Context(), q, pick); err != nil {
		writeServerError(w, r, "list governance contexts", err)
		return
	}
	if resp.Restrictions, err = s.checkRestrictions(r.Context(), q); err == nil {
		resp.Workspaces, err = s.checkWorkspaces(r.Context(), q)
	}
	if err != nil {
		writeServerError(w, r, "list restrictions and workspaces", err)
		return
	}
	runIn, err := s.runInFromRequest(r.Context(), createRunRequest{RunIn: req.RunIn})
	if err == nil && scope != nil && runIn != uuid.Nil {
		err = s.runInWithinScope(r.Context(), runIn)
	}
	choice, compose := contextChoice{RunIn: runIn}, true
	if scope != nil {
		choice, compose = scopedEffectiveChoice(scope, runIn, pick)
	}
	if err == nil && compose {
		resp.Effective, err = s.checkEffective(r.Context(), q, choice)
	}
	if err != nil {
		ceilingRunRefusal(err).write(s, w, r)
		return
	}
	resp.PortalPinsNotIncluded = slices.ContainsFunc(users, types.IsPortalPersonPrincipal)
	if scope != nil {
		resp = resp.within(scope, runIn, pick)
		if err := s.trimContextPaths(r.Context(), resp.Contexts); err != nil {
			writeServerError(w, r, "read unit scope", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// scopedEffectiveChoice is the one unit a unit admin's check resolves walls for, and whether that unit
// is theirs to read. The home unit was picked before the walls are resolved, so the walls are asked
// for that exact unit (a second pick could land elsewhere if the home changed between the reads), and
// a unit outside the scope is never composed: its composition failing would otherwise answer
// differently from its composing.
func scopedEffectiveChoice(scope map[uuid.UUID]bool, runIn uuid.UUID, home contextPick) (contextChoice, bool) {
	asked := cmp.Or(runIn, home.unit.ID)
	if !scope[asked] {
		return contextChoice{}, false
	}
	if runIn == uuid.Nil && !home.isDefault() {
		return contextChoice{RunIn: asked}, true
	}
	return contextChoice{RunIn: runIn}, true
}

// runInWithinScope refuses a unit admin's run_in of a unit they do not govern with errUnitNotAContext,
// the answer for a unit that does not exist or is not the person's: whether the person is in a unit
// outside the caller's units is not theirs to learn, so all three read the same.
func (s *Server) runInWithinScope(ctx context.Context, unit uuid.UUID) error {
	in, err := s.unitScope(ctx, unit, false)
	if err == nil && !in {
		err = errUnitNotAContext
	}
	return err
}

// trimContextPaths cuts each of a unit admin's contexts' paths to what GET /governance shows them of
// it: the units they govern, leaf first, and the parent of the topmost (scopeGovernanceRead's
// parent_walls). A unit they govern has every unit below it governed too, so those are a prefix.
func (s *Server) trimContextPaths(ctx context.Context, contexts []checkContext) error {
	for i, c := range contexts {
		n := 0
		for n < len(c.Path) {
			in, err := s.unitScope(ctx, c.Path[n].ID, false)
			if err != nil {
				return err
			}
			if !in {
				break
			}
			n++
		}
		contexts[i].Path = c.Path[:min(n+1, len(c.Path))]
	}
	return nil
}

// checkScope is a unit admin's scope over a check: the person the claims describe holds a membership
// in a unit the caller governs. It answers the in-scope units among the person's memberships, or
// writes the refusal (ok false).
func (s *Server) checkScope(w http.ResponseWriter, r *http.Request, q contextQuery) (map[uuid.UUID]bool, bool) {
	ctx := r.Context()
	ms, err := s.cfg.Store.ListMembershipsFor(ctx, q.users, q.groups, q.userType)
	if err != nil {
		writeServerError(w, r, "read unit scope", err)
		return nil, false
	}
	scope := map[uuid.UUID]bool{}
	for _, m := range ms {
		in, err := s.unitScope(ctx, m.Unit.ID, false)
		if err != nil {
			writeServerError(w, r, "read unit scope", err)
			return nil, false
		}
		if in {
			scope[m.Unit.ID] = true
		}
	}
	if len(scope) == 0 {
		s.refuseOutsideScope(w, r, "governance.check")
		return nil, false
	}
	return scope, true
}

// within is a check's answer as a unit admin may read it: the contexts, dormant memberships and
// workspace groups in the units they govern, the home context's fields only when it is one of those,
// and the effective walls only of a context that is. The restrictions are left out, as GET
// /governance leaves them out for a unit admin (scopeGovernanceRead), and so is the name of one that
// set a knob: the walls' provenance says only that a restriction did, so it names no more than the
// provenance GET /governance gives them (wallsProvenance).
func (c governanceCheckResponse) within(scope map[uuid.UUID]bool, runIn uuid.UUID, home contextPick) governanceCheckResponse {
	if !scope[c.UnitID] {
		c.governancePreviewResponse = governancePreviewResponse{}
	}
	c.Contexts = slices.DeleteFunc(c.Contexts, func(x checkContext) bool { return !scope[x.UnitID] })
	c.Dormant = slices.DeleteFunc(c.Dormant, func(x checkDormant) bool { return !scope[x.UnitID] })
	c.Restrictions = nil
	c.Workspaces = slices.DeleteFunc(c.Workspaces, func(x checkWorkspaceGroup) bool { return x.UnitID == nil || !scope[*x.UnitID] })
	if asked := cmp.Or(runIn, home.unit.ID); !scope[asked] {
		c.Effective = nil
	} else if c.Effective != nil {
		for k, p := range c.Effective.Provenance {
			if p.Layer == policyref.LayerRestriction {
				c.Effective.Provenance[k] = policyref.Provenance{Layer: p.Layer}
			}
		}
	}
	return c
}

// governanceCheckResponse is POST /governance/check's body: the home context's fields above (empty
// when it is the Default unit), every context of the person, their dormant memberships, and the
// effective walls of the context asked for (run_in) or the home one.
type governanceCheckResponse struct {
	governancePreviewResponse
	Contexts  []checkContext  `json:"contexts"`
	Dormant   []checkDormant  `json:"dormant"`
	Effective *checkEffective `json:"effective"`
	// Restrictions are the deny-only lists that cover the person, in every unit they run in.
	Restrictions []checkRestriction `json:"restrictions,omitempty"`
	// Workspaces are the workspaces the person owns, grouped by the unit each is pinned to (a nil
	// unit_id is the group pinned to none).
	Workspaces []checkWorkspaceGroup `json:"workspaces,omitempty"`
	// PortalPinsNotIncluded is set when a previewed subject is an issuer portal's person. A portal's
	// unit pin places its people only on a request that comes through that portal, and one person can
	// sit under several portals, so the preview names no pin and may differ from where a portal run lands.
	PortalPinsNotIncluded bool `json:"portal_pins_not_included,omitempty"`
}

// checkRestriction is one restriction covering the person.
type checkRestriction struct {
	ID      uuid.UUID               `json:"id"`
	Name    string                  `json:"name"`
	Spec    types.RestrictionSpec   `json:"spec"`
	Limits  types.RestrictionLimits `json:"limits"`
	Contact *policyref.Contact      `json:"contact,omitempty"`
}

// checkWorkspaceGroup is the person's workspaces pinned to one unit.
type checkWorkspaceGroup struct {
	UnitID   *uuid.UUID `json:"unit_id"`
	UnitName string     `json:"unit_name,omitempty"`
	Count    int        `json:"count"`
	Names    []string   `json:"names"`
}

// unitPathLink is one unit of a path.
type unitPathLink struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// checkContext is one unit the person may run in. Home marks the one a run that names none runs in;
// Path is the unit and those above it, leaf first.
type checkContext struct {
	UnitID   uuid.UUID      `json:"unit_id"`
	UnitName string         `json:"unit_name"`
	Home     bool           `json:"home"`
	Legacy   bool           `json:"legacy"`
	Path     []unitPathLink `json:"path"`
}

// checkDormant is a legacy membership another legacy membership outranks for this person: it places
// them nowhere until promoted or until the one above it goes.
type checkDormant struct {
	MembershipID uuid.UUID `json:"membership_id"`
	UnitID       uuid.UUID `json:"unit_id"`
	UnitName     string    `json:"unit_name"`
}

// checkEffective is one context's resolved walls, after the Wardyn boundary, and which layer set each
// knob. Provenance is the leaf-level record, built from the context's ceiling (contextWalls); a run's
// own provenance is built by its resolution steps from the run's policy, so the two can differ.
// PathProvenance names, where Provenance names the leaf, the unit on the path that changed the value,
// and is Provenance on every other knob. It names the units above the leaf, so it is a security-tier
// read: absent for any other caller (a unit admin), whom contextWalls gives the leaf-level Provenance
// alone.
type checkEffective struct {
	Ceiling        types.RunPolicySpec    `json:"ceiling"`
	Limits         types.GovernanceLimits `json:"limits"`
	Provenance     knobProvenance         `json:"provenance"`
	PathProvenance knobProvenance         `json:"path_provenance,omitempty"`
}

// checkContexts lists q's contexts and dormant memberships from the rows the selection reads
// (activeMemberships), plus the Default unit when no permanent row places the person. home is the
// selection with no choice.
func (s *Server) checkContexts(ctx context.Context, q contextQuery, home contextPick) ([]checkContext, []checkDormant, error) {
	ms, err := s.cfg.Store.ListMembershipsFor(ctx, q.users, q.groups, q.userType)
	if err != nil {
		return nil, nil, err
	}
	units, err := s.unitOutlines(ctx)
	if err != nil {
		return nil, nil, err
	}
	byID := unitsByID(units)
	active := activeMemberships(ms)
	contexts := []checkContext{}
	add := func(id uuid.UUID, legacy bool) {
		if !slices.ContainsFunc(contexts, func(c checkContext) bool { return c.UnitID == id }) {
			contexts = append(contexts, checkContext{UnitID: id, UnitName: byID[id].Name, Home: id == home.unit.ID, Legacy: legacy, Path: unitPath(byID, id)})
		}
	}
	for _, m := range active {
		add(m.Unit.ID, m.Membership.Legacy)
	}
	// An elevation is a candidate only when asked for (pickContext), so with none but elevations the
	// Default unit is still the home context, and still one to choose.
	if !slices.ContainsFunc(active, func(m store.MembershipMatch) bool { return m.Membership.ExpiresAt == nil }) {
		add(store.DefaultUnitID, false)
	}
	dormant := []checkDormant{}
	for _, m := range ms {
		if !slices.ContainsFunc(active, func(a store.MembershipMatch) bool { return a.Membership.ID == m.Membership.ID }) {
			dormant = append(dormant, checkDormant{MembershipID: m.Membership.ID, UnitID: m.Unit.ID, UnitName: m.Unit.Name})
		}
	}
	return contexts, dormant, nil
}

// unitPath is id and the units above it, leaf first, bounded as the stored depth is.
func unitPath(byID map[uuid.UUID]types.GovernanceUnit, id uuid.UUID) []unitPathLink {
	path := []unitPathLink{}
	for cur := &id; cur != nil && len(path) <= store.MaxUnitDepthCap; {
		row, ok := byID[*cur]
		if !ok {
			break
		}
		path = append(path, unitPathLink{ID: row.ID, Name: row.Name})
		cur = row.ParentID
	}
	return path
}

// checkEffective resolves q's context under choice by the enforcement path's own steps: the context
// ceiling (contextCeiling, the body of resolveContext), its restrictions, and then the boundary
// (contextWalls).
func (s *Server) checkEffective(ctx context.Context, q contextQuery, choice contextChoice) (*checkEffective, error) {
	deployment := governanceCeiling{Spec: s.cfg.DefaultPolicy.Clone(), MemberDefault: s.memberDefaultFor(s.cfg.DefaultPolicy.Resources)}
	base, err := s.contextCeilingBelowRestrictions(ctx, q, choice, deployment)
	if err != nil {
		return nil, err
	}
	c, err := s.applyRestrictions(ctx, q, base)
	if err != nil {
		return nil, err
	}
	b, err := s.governanceBoundary(ctx)
	if err != nil {
		return nil, err
	}
	return contextWalls(deployment, base, c, b, s.specReadTierFor(ctx))
}

// contextWalls is context c, which is base after its restrictions (c is base when none apply), met
// with boundary b. Provenance records the deployment, then base's unit on each knob it changed, then
// the restriction that narrowed a knob, then the boundary, and marks a knob a lock above fixes
// (markLocked, which a run's provenance also uses). A run's provenance is not this record: it starts
// from the run's own policy and credits the ceiling only where clamping changed a value.
// For a standalone unit, base's unit is credited on every knob, since its walls do not follow the
// deployment, except a size it omits. PathProvenance the same with base's path step by step
// (ResolvedUnit.PathProvenance) in place of its unit. POST /governance/check and GET /governance both
// answer through it, each redacting the ceiling at its own caller's tier, and giving PathProvenance to
// a security-tier caller only.
func contextWalls(deployment, base, c governanceCeiling, b types.Boundary, tier specReadTier) (*checkEffective, error) {
	prov := startProvenance(deploymentProvenance)
	if u := base.Unit; u != nil && u.StandaloneRoot && !base.Operator {
		// A standalone unit's walls do not follow the deployment default, so each is the unit's even
		// where it equals the deployment's; only a size the unit omits is the deployment's.
		prov = startProvenance(base.provenance())
		if u.AuthoredResources == (types.ResourceLimits{}) {
			prov["resources"] = deploymentProvenance
		}
	} else {
		prov.setBy(base.provenance(), deployment.Spec, base.Spec)
	}
	path := startProvenance(deploymentProvenance)
	if base.Unit != nil && base.Unit.PathProvenance != nil {
		path = maps.Clone(base.Unit.PathProvenance)
	}
	for name, by := range c.restrictionKnobs {
		by.RestrictionID = "" // the id is stored with a run's record to find its contact, never served
		prov[name] = by
		path[name] = by
	}
	bounded, err := boundCeiling(b, c)
	if err != nil {
		return nil, err
	}
	prov.setBy(boundaryProvenance, c.Spec, bounded.Spec)
	path.setBy(boundaryProvenance, c.Spec, bounded.Spec)
	prov.markLocked(bounded)
	out := &checkEffective{Ceiling: redactSpecForRead(bounded.Spec, tier), Limits: bounded.Limits, Provenance: prov}
	if tier != specReadMember {
		out.PathProvenance = path
	}
	return out, nil
}

// normalizeGovernancePreviewClaims lowercases, trims and de-duplicates one
// claim list, preserving ORDER, which is the user tier's tie-break
// (array_position).
//
// User subjects only. Assignments are stored lowercased
// (validateGovernanceMembership) and enforcement input arrives already folded
// (capabilitySubjects), so skipping this would answer "no assignment matches"
// for a claim typed `Eng` that the real run matches. It is not a plain ToLower: strings.ToLower is a Unicode fold (U+212A becomes
// 'k', U+0130 becomes 'i') and would answer for a different human's row than the
// run resolves. Users go through types.CanonicalUserSubject, as capabilitySubjects
// and the write boundaries do; groups through normalizeGovernancePreviewGroups.
func normalizeGovernancePreviewClaims(in []string, field string) ([]string, string) {
	if len(in) > maxGovernancePreviewClaims {
		return nil, fmt.Sprintf("%s: at most %d claims", field, maxGovernancePreviewClaims)
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if c := types.CanonicalUserSubject(v); c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, ""
}

// normalizeGovernancePreviewGroups is the GROUP half; it calls the snapshot's
// own normalizer (types.CanonicalGroupSubject) rather than restating it.
//
// A plain ToLower folds U+212A KELVIN SIGN to 'k', so "Kubernetes-admins" matched
// the real group "kubernetes-admins" while enforcement refuses the claim
// (ok=false) and drops it. It is dropped here too, not a 400, so preview and
// login agree. The count cap and de-duplication match the user half.
//
// Residual: enforcement also stamps the snapshot truncated on a drop, so
// effectiveCeiling answers errGroupsSnapshotStale (403) when a group-tier
// assignment exists. The preview has no field for that and reports the claim as
// unmatched, which is closer to enforcement than the fold was.
func normalizeGovernancePreviewGroups(in []string) ([]string, string) {
	if len(in) > maxGovernancePreviewClaims {
		return nil, fmt.Sprintf("groups: at most %d claims", maxGovernancePreviewClaims)
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		c, ok := types.CanonicalGroupSubject(v)
		if !ok {
			continue // no login snapshot can carry it; enforcement drops it too
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, ""
}

// checkRestrictions lists the restrictions covering q, in name order.
func (s *Server) checkRestrictions(ctx context.Context, q contextQuery) ([]checkRestriction, error) {
	list, err := s.restrictionsFor(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]checkRestriction, 0, len(list))
	for _, r := range list {
		out = append(out, checkRestriction{ID: r.ID, Name: r.Name, Spec: r.Spec, Limits: r.Limits, Contact: r.Contact})
	}
	return out, nil
}

// checkWorkspaces groups the workspaces q's users own by owning unit: the pinned groups in unit-name
// order, then the unpinned one.
func (s *Server) checkWorkspaces(ctx context.Context, q contextQuery) ([]checkWorkspaceGroup, error) {
	out := []checkWorkspaceGroup{}
	if s.cfg.Store == nil || len(q.users) == 0 {
		return out, nil
	}
	all, err := s.cfg.Store.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	byUnit := map[uuid.UUID]*checkWorkspaceGroup{}
	var unpinned checkWorkspaceGroup
	for _, ws := range all {
		if ws.OwnedBy == "" || !slices.Contains(q.users, ws.OwnedBy) {
			continue
		}
		g := &unpinned
		if ws.OwningUnitID != nil {
			if byUnit[*ws.OwningUnitID] == nil {
				id := *ws.OwningUnitID
				byUnit[id] = &checkWorkspaceGroup{UnitID: &id, UnitName: ws.OwningUnitName}
			}
			g = byUnit[*ws.OwningUnitID]
		}
		g.Count++
		g.Names = append(g.Names, ws.Name)
	}
	for _, g := range byUnit {
		slices.Sort(g.Names)
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b checkWorkspaceGroup) int { return strings.Compare(a.UnitName, b.UnitName) })
	if unpinned.Count > 0 {
		slices.Sort(unpinned.Names)
		out = append(out, unpinned)
	}
	return out, nil
}
