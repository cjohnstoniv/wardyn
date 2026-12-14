// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The Wardyn boundary's write surface (#2945): GET/PUT /governance/boundary and POST
// /governance/dry-run, on the security tier (routes.go). A write is a covered governance write: held
// for a second human when WARDYN_GOVERNANCE_SECOND_HUMAN is on, never exempt, since nothing proves a
// replacement only narrows (leaving hard_limits widens every run back to its profile).

const (
	govKindBoundary = types.GovernanceTargetBoundary
	govBoundaryKey  = "boundary"

	// boundaryWriteAction is the boundary's own audit action; its mode and was_mode keys say when a
	// write changed the mode. The second human's propose and approve rows are governance.change.*.
	boundaryWriteAction = "governance.boundary.write"

	// breakGlassReasonHeader carries the reason an admin-token break-glass run gives.
	breakGlassReasonHeader = "X-Wardyn-Break-Glass-Reason"
)

// boundaryState is the part of the boundary a write replaces and an approval compares.
func boundaryState(b types.Boundary) types.BoundaryWrite {
	w := types.BoundaryWrite{Mode: b.Mode, Spec: b.Spec, Limits: b.Limits, Contact: b.Contact}
	if len(b.LockedKnobs) > 0 {
		locks := slices.Clone(b.LockedKnobs)
		w.LockedKnobs = &locks
	}
	if len(b.DomainReasons) > 0 {
		reasons := maps.Clone(b.DomainReasons)
		w.DomainReasons = &reasons
	}
	return w
}

// boundaryLocksRefusal checks a boundary write's locks against the units as they stand: an unknown
// knob is a 422, and a lock newly binding a knob a unit states with another value is a 409 naming
// them (clearing their values would widen them). body's list is normalized in place.
func boundaryLocksRefusal(body *types.BoundaryWrite, cur types.Boundary, units []types.GovernanceUnit) *unitWriteError {
	if body.LockedKnobs == nil {
		return nil
	}
	locks, msg := normalizeLockedKnobs(*body.LockedKnobs)
	if msg != "" {
		return writeRefusal(http.StatusUnprocessableEntity, reasonBoundaryInvalid, "invalid Wardyn boundary: %s", msg)
	}
	body.LockedKnobs = &locks
	after := types.Boundary{Mode: body.Mode, Spec: body.Spec, Limits: body.Limits, LockedKnobs: locks}
	if conflicts := boundaryLockConflicts(units, cur, after); len(conflicts) > 0 {
		return writeRefusal(http.StatusConflict, reasonUnitKnobLocked,
			"these units set a knob this boundary locks to another value; change them first: %s", strings.Join(conflicts, ", "))
	}
	return nil
}

// boundaryGrants is the eligible grants a stored boundary holds.
func boundaryGrants(b types.Boundary) []types.GrantSpec {
	if b.Spec.EligibleGrants == nil {
		return nil
	}
	return *b.Spec.EligibleGrants
}

// validateBoundary refuses a write the boundary cannot hold: a missing or unknown mode, a bad
// contact, or knobs validateBoundarySpec refuses. An all-empty contact is stored as none.
func validateBoundary(b *types.BoundaryWrite) error { return validateBoundaryHolding(b, nil) }

// validateBoundaryHolding is validateBoundary for a replacement of a stored boundary: held is the
// grants it holds, which a write that leaves one unchanged does not refuse (authoredAPIKeyApprovalRefusal).
func validateBoundaryHolding(b *types.BoundaryWrite, held []types.GrantSpec) error {
	if b.Mode != types.BoundaryNoLimits && b.Mode != types.BoundaryHardLimits {
		return errors.New("mode is required: no_limits or hard_limits")
	}
	if b.Contact != nil && b.Contact.IsZero() {
		b.Contact = nil
	}
	if b.Contact != nil {
		if err := policyref.Validate(*b.Contact); err != nil {
			return err
		}
	}
	return validateBoundarySpec(b.Spec, b.Limits, held)
}

// validateBoundarySpec refuses knobs the boundary cannot hold. They are judged by the validator a
// stored policy passes (an unnamed confinement floor reads as the lowest), so a boundary allowlist,
// deny list or grant is spelled as a policy's is.
func validateBoundarySpec(sp types.BoundarySpec, limits types.BoundaryLimits, held []types.GrantSpec) error {
	if sp.AllowAllEgress != nil && *sp.AllowAllEgress && sp.AllowedDomains != nil {
		return errors.New("allow_all_egress true allows every host, so allowed_domains bounds nothing: name one of them")
	}
	if sp.DataOut != nil {
		if err := validateDataOut(*sp.DataOut); err != nil {
			return err
		}
	}
	if err := validateLocalFolders(sp.LocalFolders); err != nil {
		return err
	}
	if m := limits.MaxEndAheadSec; m != nil && *m <= 0 {
		return errors.New("limits.max_end_ahead_sec must be a positive number of seconds; omit it for no limit")
	}
	spec := types.RunPolicySpec{MinConfinementClass: types.CC1}
	if sp.AllowedDomains != nil {
		spec.AllowedDomains = *sp.AllowedDomains
	}
	if sp.DeniedDomains != nil {
		spec.DeniedDomains = *sp.DeniedDomains
	}
	if sp.AllowAllEgress != nil {
		spec.AllowAllEgress = *sp.AllowAllEgress
	}
	if sp.MinConfinementClass != nil {
		spec.MinConfinementClass = *sp.MinConfinementClass
	}
	if sp.EligibleGrants != nil {
		spec.EligibleGrants = *sp.EligibleGrants
	}
	spec.Desktop = sp.Desktop
	if err := validateAllowedDomainsCount(spec.AllowedDomains); err != nil {
		return err
	}
	if err := validateVCSCaps(sp.AzureDevOpsCapabilities, sp.GitHubCapabilities); err != nil {
		return err
	}
	if err := validateBoundarySecretHeaders(sp.ProviderSecretHeaders); err != nil {
		return err
	}
	return validateAuthoredPolicySpecHolding(spec, held)
}

// handleGetBoundary returns the boundary, with the ETag PUT's If-Match is judged against.
func (s *Server) handleGetBoundary(w http.ResponseWriter, r *http.Request) {
	b, err := s.governanceBoundary(r.Context())
	if err != nil {
		writeServerError(w, r, "read the Wardyn boundary", err)
		return
	}
	w.Header().Set("ETag", computeETag(boundaryState(b)))
	b.SaveHeldForApproval = s.governanceSaveHeld(r)
	writeJSON(w, http.StatusOK, b)
}

// handlePutBoundary replaces the boundary: applied directly with the switch off (or by the admin
// token, audited as the bypass), held for a second human with it on. A direct write re-reads, checks and
// writes on one transaction under the boundary target lock, as an approval applies a held one, so two
// overlapping writes cannot each check the boundary as it stood before the other.
func (s *Server) handlePutBoundary(w http.ResponseWriter, r *http.Request) {
	bs, ok := s.cfg.Store.(store.BoundaryStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonBoundaryInvalid, "this store keeps no Wardyn boundary")
		return
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	var body types.BoundaryWrite
	if !decodeStrict(w, r, &body) {
		return
	}
	ctx := r.Context()
	if mode == govQueue {
		s.proposeBoundaryWrite(w, r, bs, body)
		return
	}
	var before, after types.BoundaryWrite
	var reasonsBefore, reasonsAfter map[string]string
	var saved types.Boundary
	write := func(q store.Querier, cur types.Boundary, put func(types.BoundaryWrite) (types.Boundary, error)) error {
		chk, err := s.checkBoundaryWrite(ctx, q, r, body, cur)
		if err != nil {
			return err
		}
		before, after, reasonsBefore, reasonsAfter = chk.before, chk.after, cur.DomainReasons, chk.reasons
		saved, err = put(chk.body)
		return err
	}
	by := principalFromRequest(r)
	err := s.writeGovernance(ctx, func(q store.Querier) error {
		// The graph lock first, then the boundary's, as applyBoundaryChange takes them: a unit deciders write
		// holds the graph lock and reads the boundary, so a boundary that newly locks the knob and that write
		// each read the other's commit.
		if err := store.LockGovernanceGraph(ctx, q); err != nil {
			return err
		}
		if err := store.LockGovernanceTarget(ctx, q, govKindBoundary); err != nil {
			return err
		}
		cur, err := store.GetBoundaryQ(ctx, q)
		if err != nil {
			return err
		}
		return write(q, cur, func(b types.BoundaryWrite) (types.Boundary, error) { return store.PutBoundaryQ(ctx, q, b, by) })
	})
	if errors.Is(err, errGovernanceTxUnsupported) {
		// A store with no governance transaction (a test double): the same checks on its own read and write.
		var cur types.Boundary
		if cur, err = bs.GetBoundary(ctx); err == nil {
			err = write(nil, cur, func(b types.BoundaryWrite) (types.Boundary, error) { return bs.PutBoundary(ctx, b, by) })
		}
	}
	if writeMembershipTreeError(w, r, "write the Wardyn boundary", err) {
		return
	}
	data := boundaryAuditData(before, after)
	addDomainReasonsAudit(data, reasonsBefore, reasonsAfter)
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), by, boundaryWriteAction, govBoundaryKey, "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindBoundary, govBoundaryKey, "success", nil)
	}
	w.Header().Set("ETag", computeETag(boundaryState(saved)))
	writeJSON(w, http.StatusOK, saved)
}

// proposeBoundaryWrite holds a boundary write for a second human, checked against the boundary as read now; the
// approval checks it again under the boundary target lock (applyBoundaryChange). The payload is the body as sent,
// so an omitted reasons map stays omitted and keeps the reasons stored at approval.
func (s *Server) proposeBoundaryWrite(w http.ResponseWriter, r *http.Request, bs store.BoundaryStore, body types.BoundaryWrite) {
	cur, err := bs.GetBoundary(r.Context())
	if err == nil {
		var chk boundaryWriteCheck
		if chk, err = s.checkBoundaryWrite(r.Context(), nil, r, body, cur); err == nil {
			payload := chk.body
			payload.DomainReasons = body.DomainReasons
			s.proposeGovernanceChange(w, r, govProposal{
				kind: govKindBoundary, op: "replace", key: govBoundaryKey, payload: payload,
				before: chk.before, after: chk.after, changed: changedPaths(chk.before, chk.after), baseState: chk.before,
			})
			return
		}
	}
	writeMembershipTreeError(w, r, "write the Wardyn boundary", err)
}

// boundaryWriteCheck is what checkBoundaryWrite decided: the body to store (the stored locks for omitted ones,
// and the reasons Check returned), the boundary before, the body as the comparisons see it, and the reasons.
type boundaryWriteCheck struct {
	body, before, after types.BoundaryWrite
	reasons             map[string]string
}

// checkBoundaryWrite runs a boundary write's checks against cur, in order: the document, If-Match, the
// absent-locks default, the locks against the units, and the reason rule. q is the write's transaction, nil
// outside one. Each refusal is a *unitWriteError.
func (s *Server) checkBoundaryWrite(ctx context.Context, q store.Querier, r *http.Request, body types.BoundaryWrite, cur types.Boundary) (boundaryWriteCheck, error) {
	if err := validateBoundaryHolding(&body, boundaryGrants(cur)); err != nil {
		return boundaryWriteCheck{}, writeRefusal(http.StatusBadRequest, reasonBoundaryInvalid, "invalid Wardyn boundary: %s", err.Error())
	}
	before := boundaryState(cur)
	if !ifMatchSatisfied(r, computeETag(before)) {
		return boundaryWriteCheck{}, writeRefusal(http.StatusPreconditionFailed, reasonBoundaryStale,
			"%s", "If-Match does not match the current Wardyn boundary — GET /governance/boundary again and retry")
	}
	if body.LockedKnobs == nil {
		body.LockedKnobs = before.LockedKnobs // absent keeps the stored locks, and the diff says so
	}
	if body.LockedKnobs != nil {
		var units []types.GovernanceUnit
		var err error
		if q != nil {
			units, err = store.ListGovernanceUnitsQ(ctx, q)
		} else {
			units, err = s.unitTreeRows(ctx)
		}
		if err != nil {
			return boundaryWriteCheck{}, err
		}
		if ref := boundaryLocksRefusal(&body, cur, units); ref != nil {
			return boundaryWriteCheck{}, ref
		}
		if err := s.boundaryDeciderLockRefusal(ctx, q, body, cur, units); err != nil {
			return boundaryWriteCheck{}, err
		}
	}
	return s.checkBoundaryContent(body, cur, before, nil)
}

// checkBoundaryContent is the reason rule, then the bound-knob refusal, on a boundary write that passed its other
// checks. m is set only by materializeListSource.
func (s *Server) checkBoundaryContent(body types.BoundaryWrite, cur types.Boundary, before types.BoundaryWrite, m *listMaterialize) (boundaryWriteCheck, error) {
	chk, err := s.boundaryReasons(body, cur, before)
	if err != nil {
		return chk, err
	}
	return chk, boundaryBoundKnobRefusal(cur, chk.body, chk.reasons, m)
}

// boundaryReasons applies the reason rule to a boundary write that passed its other checks.
func (s *Server) boundaryReasons(body types.BoundaryWrite, cur types.Boundary, before types.BoundaryWrite) (boundaryWriteCheck, error) {
	reasons, err := s.checkDomainReasons(boundaryAllowlist(cur.Spec), cur.DomainReasons, boundaryAllowlist(body.Spec), body.DomainReasons)
	if err != nil {
		return boundaryWriteCheck{}, err
	}
	stored := maps.Clone(reasons)
	if stored == nil {
		stored = map[string]string{}
	}
	out := boundaryWriteCheck{body: body, before: before, after: body, reasons: reasons}
	out.body.DomainReasons = &stored
	out.after.DomainReasons = nil
	if len(reasons) > 0 {
		cmp := maps.Clone(reasons)
		out.after.DomainReasons = &cmp
	}
	return out, nil
}

func boundaryAuditData(before, after types.BoundaryWrite) map[string]any {
	return map[string]any{"mode": after.Mode, "was_mode": before.Mode, "changed": changedPaths(before, after)}
}

// boundaryReplayRefusal is what a held replacement is refused with against the boundary as it now
// stands: stale when it moved since the proposal was reviewed, else invalid when the replacement
// itself is, judged against the grants the stored boundary holds.
func boundaryReplayRefusal(held *types.BoundaryWrite, cur types.Boundary, baseHash string) error {
	if computeETag(boundaryState(cur)) != baseHash {
		return store.ErrGovernanceChangeStale
	}
	if err := validateBoundaryHolding(held, boundaryGrants(cur)); err != nil {
		return writeRefusal(http.StatusBadRequest, reasonBoundaryInvalid, "invalid Wardyn boundary: %s", err.Error())
	}
	return nil
}

// applyBoundaryChange applies a held replacement inside the decision transaction: the graph lock, then the
// target lock, the boundary as it now stands compared with what the proposal reviewed, then the write on q.
func applyBoundaryChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var held types.BoundaryWrite
	if err := decodeHeldPayload(ch.Payload, &held); err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: payload: %w", ch.ID, err)
	}
	if err := store.LockGovernanceGraph(ctx, q); err != nil {
		return govApplied{}, err
	}
	if err := store.LockGovernanceTarget(ctx, q, govKindBoundary); err != nil {
		return govApplied{}, err
	}
	cur, err := store.GetBoundaryQ(ctx, q)
	if err != nil {
		return govApplied{}, err
	}
	if err := boundaryReplayRefusal(&held, cur, ch.BaseHash); err != nil {
		return govApplied{}, err
	}
	before := boundaryState(cur)
	if held.LockedKnobs != nil {
		units, err := store.ListGovernanceUnitsQ(ctx, q)
		if err != nil {
			return govApplied{}, err
		}
		if ref := boundaryLocksRefusal(&held, cur, units); ref != nil {
			return govApplied{}, ref
		}
		if err := s.boundaryDeciderLockRefusal(ctx, q, held, cur, units); err != nil {
			return govApplied{}, err
		}
	}
	// The reason rule against the boundary stored now: a payload that omits the map (or predates it) keeps the
	// stored reasons here, and the store writes the map this returns.
	chk, err := s.checkBoundaryContent(held, cur, before, nil)
	if err != nil {
		return govApplied{}, err
	}
	if _, err := store.PutBoundaryQ(ctx, q, chk.body, principalFromRequest(r)); err != nil {
		return govApplied{}, err
	}
	data := boundaryAuditData(before, chk.after)
	addDomainReasonsAudit(data, cur.DomainReasons, chk.reasons)
	return govApplied{action: boundaryWriteAction, target: govBoundaryKey, data: data}, nil
}

// boundaryReport is POST /governance/dry-run's answer: every layer and row the boundary as drafted
// would narrow in hard_limits, knob by knob, computed by boundaryMeet, the function the resolve calls.
// Rows the boundary leaves as they are are not listed. Target is always "boundary".
type boundaryReport struct {
	Target         string                 `json:"target"`
	Deployment     []boundaryChange       `json:"deployment"`
	Units          []boundaryReportRow    `json:"units"`
	StoredPolicies []boundaryReportRow    `json:"stored_policies"`
	Memberships    []boundaryReportAssign `json:"memberships"`
	// ProviderRows are the Azure DevOps provider rows the drafted capability cap narrows; GitHub's lists
	// live on components and policies, so none is listed here. Always a non-nil slice.
	ProviderRows []boundaryProviderCap `json:"provider_rows"`
	// ProviderSecretHeaders are the model providers' secret-backed gateway headers the drafted
	// provider_secret_headers does not allow, whose runs it would refuse. Always a non-nil slice.
	ProviderSecretHeaders []boundarySecretHeaderStop `json:"provider_secret_headers"`
}

// boundarySecretHeaderStop is one header the drafted boundary stops: its provider, name and gateway host.
type boundarySecretHeaderStop struct {
	Provider string `json:"provider"`
	Header   string `json:"header"`
	Host     string `json:"host"`
}

type boundaryReportRow struct {
	ID      uuid.UUID        `json:"id"`
	Name    string           `json:"name"`
	Changes []boundaryChange `json:"changes"`
}

type boundaryReportAssign struct {
	ID          uuid.UUID        `json:"id"`
	SubjectType string           `json:"subject_type"`
	Subject     string           `json:"subject"`
	UnitID      uuid.UUID        `json:"unit_id"`
	UnitName    string           `json:"unit_name"`
	Changes     []boundaryChange `json:"changes"`
}

// handleBoundaryDryRun is POST /governance/dry-run. A body whose target is boundary, or that names
// none, reports what the drafted boundary (the body's spec and limits, judged in hard_limits whatever
// its mode) would narrow; any other target is governance_dry_run.go's. It writes nothing.
func (s *Server) handleBoundaryDryRun(w http.ResponseWriter, r *http.Request) {
	raw, ok := readCappedBody(w, r, maxJSONBody, "request body")
	if !ok {
		return
	}
	var head dryRunTarget
	_ = json.Unmarshal(raw, &head) // the strict decode of its target refuses a body that does not parse
	if head.Target != "" && head.Target != dryRunTargetBoundary {
		s.treeDryRun(w, r, head.Target, raw)
		return
	}
	if s.isUnitAdminCaller(r.Context()) {
		// The route is on the unit-admin tier for its unit targets; the boundary is never a unit admin's.
		s.refuseOutsideScope(w, r, "governance.boundary")
		return
	}
	var body struct {
		dryRunTarget
		types.BoundaryWrite
	}
	if msg := strictJSON(raw, &body); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, msg)
		return
	}
	var held []types.GrantSpec
	if bs, ok := s.cfg.Store.(store.BoundaryStore); ok {
		cur, err := bs.GetBoundary(r.Context())
		if err != nil {
			writeServerError(w, r, "read the Wardyn boundary", err)
			return
		}
		held = boundaryGrants(cur)
	}
	if err := validateBoundarySpec(body.Spec, body.Limits, held); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonBoundaryInvalid, "invalid Wardyn boundary: "+err.Error())
		return
	}
	report, err := s.boundaryDryRun(r.Context(), types.Boundary{Mode: types.BoundaryHardLimits, Spec: body.Spec, Limits: body.Limits})
	if err != nil {
		writeServerError(w, r, "Wardyn boundary dry run", err)
		return
	}
	report.Target = dryRunTargetBoundary
	writeJSON(w, http.StatusOK, report)
}

// boundaryDryRun meets the deployment default, each profile as it composes, each stored policy and so
// each assignment with b. The values shown pass the read redaction of the caller's tier.
func (s *Server) boundaryDryRun(ctx context.Context, b types.Boundary) (boundaryReport, error) {
	tier := s.specReadTierFor(ctx)
	meet := func(spec types.RunPolicySpec, limits types.GovernanceLimits) ([]boundaryChange, error) {
		after, afterLimits, _, err := boundaryMeet(b, spec, limits)
		if err != nil {
			return nil, err
		}
		return boundaryChanges(redactSpecForRead(spec, tier), redactSpecForRead(after, tier), limits, afterLimits), nil
	}
	report := boundaryReport{Units: []boundaryReportRow{}, StoredPolicies: []boundaryReportRow{}, Memberships: []boundaryReportAssign{},
		ProviderRows: []boundaryProviderCap{}, ProviderSecretHeaders: []boundarySecretHeaderStop{}}
	var err error
	if report.Deployment, err = meet(s.cfg.DefaultPolicy, types.GovernanceLimits{}); err != nil {
		return boundaryReport{}, err
	}
	if report.ProviderRows, err = s.boundaryProviderRows(ctx, b); err != nil {
		return boundaryReport{}, err
	}
	if s.cfg.Store != nil {
		sc, err := s.cfg.Store.GetSiteConfig(ctx)
		if err != nil {
			return boundaryReport{}, fmt.Errorf("read the model providers: %w", err)
		}
		for _, m := range uncoveredSecretHeaders(b.Spec.ProviderSecretHeaders, sc.ModelProviders, nil) {
			report.ProviderSecretHeaders = append(report.ProviderSecretHeaders, boundarySecretHeaderStop{Provider: m[0], Header: m[1], Host: m[2]})
		}
	}
	if s.cfg.Store == nil {
		return report, nil
	}
	profiles, err := s.resolveAllUnits(ctx)
	if err != nil {
		return boundaryReport{}, fmt.Errorf("list governance profiles: %w", err)
	}
	byProfile := map[uuid.UUID]boundaryReportRow{}
	for _, p := range profiles {
		if p.Err != nil || p.Resolved == nil {
			continue // a profile that does not compose resolves to no ceiling at all
		}
		if p.Row.Kind == types.UnitKindDefault {
			continue // its walls are the deployment default, reported above
		}
		changes, err := meet(p.Resolved.Ceiling, p.Resolved.Limits)
		if err != nil {
			return boundaryReport{}, err
		}
		if len(changes) > 0 {
			row := boundaryReportRow{ID: p.Row.ID, Name: p.Row.Name, Changes: changes}
			report.Units = append(report.Units, row)
			byProfile[p.Row.ID] = row
		}
	}
	policies, err := s.cfg.Store.ListPolicies(ctx)
	if err != nil {
		return boundaryReport{}, fmt.Errorf("list policies: %w", err)
	}
	for _, p := range policies {
		changes, err := meet(p.Spec, types.GovernanceLimits{})
		if err != nil {
			return boundaryReport{}, err
		}
		if len(changes) > 0 {
			report.StoredPolicies = append(report.StoredPolicies, boundaryReportRow{ID: p.ID, Name: p.Name, Changes: changes})
		}
	}
	assignments, err := s.cfg.Store.ListGovernanceMemberships(ctx)
	if err != nil {
		return boundaryReport{}, fmt.Errorf("list governance assignments: %w", err)
	}
	for _, a := range assignments {
		if row, ok := byProfile[a.UnitID]; ok {
			report.Memberships = append(report.Memberships, boundaryReportAssign{ID: a.ID, SubjectType: string(a.SubjectType),
				Subject: a.Subject, UnitID: a.UnitID, UnitName: row.Name, Changes: row.Changes})
		}
	}
	return report, nil
}

type breakGlassKey struct{}

// breakGlassReason is the reason the admin token gave for this request's break-glass run, or "".
func breakGlassReason(ctx context.Context) string {
	reason, _ := ctx.Value(breakGlassKey{}).(string)
	return reason
}

// admitBreakGlass is POST /runs' break-glass door (#2946), run before anything resolves a ceiling, and
// at preflight and policy preview, so they answer as the launch does. An admin-token run is a
// break-glass run only when it would lift something (breakGlassLifts). Then it must give a reason in
// X-Wardyn-Break-Glass-Reason (refused 400 without one), and with one the request is stamped so the
// run is tagged break_glass. The boundary binds the run either way. Every other caller, and an
// admin-token request that lifts nothing, passes untouched: the header means nothing to them.
func (s *Server) admitBreakGlass(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if !isAdminTokenCaller(r) {
		return r, true
	}
	lifts, err := s.breakGlassLifts(r.Context())
	if err != nil {
		writeServerError(w, r, "read the Wardyn boundary", err)
		return r, false
	}
	if !lifts {
		return r, true
	}
	reason := strings.TrimSpace(r.Header.Get(breakGlassReasonHeader))
	if reason == "" || utf8.RuneCountInString(reason) > maxGovernanceRejectReasonLen || !controlCharFree(reason) {
		writeErrorReason(w, http.StatusBadRequest, reasonBreakGlassReasonRequired,
			"the Wardyn boundary is in hard_limits and units with their own walls or restrictions exist: an admin-token run lifts their walls, so it is a break-glass run and needs a reason in the "+breakGlassReasonHeader+
				" header (at most 512 characters, no control characters)")
		return r, false
	}
	return r.WithContext(context.WithValue(r.Context(), breakGlassKey{}, reason)), true
}

// breakGlassLifts reports whether an admin-token run would lift anything: the boundary is in
// hard_limits and at least one unit with its own walls exists, whose walls the admin token stands
// outside. The Default unit (the deployment default) does not count: the admin token never was held
// to it; nor does a pass-through unit, which adds nothing. With no such unit there is nothing to
// lift, so the run is an ordinary one, bound by the boundary, untagged. A restriction is a wall the
// admin token stands outside too, so one existing counts like a unit with its own walls. A boundary
// that bounds nothing (the fresh-install seed) asks no reason, restrictions or not, as no_limits.
func (s *Server) breakGlassLifts(ctx context.Context) (bool, error) {
	b, err := s.governanceBoundary(ctx)
	if err != nil || !b.HardLimits() || boundaryBoundsNothing(b, boundaryOverlay(b)) {
		return false, err
	}
	units, err := s.cfg.Store.CountOwnWallsUnits(ctx)
	if err != nil || units > 0 {
		return units > 0, err
	}
	rs, ok := s.restrictionStore()
	if !ok {
		return false, nil
	}
	n, err := rs.CountRestrictions(ctx)
	return n > 0, err
}

// stampBreakGlass records a break-glass run on its run.create datum and writes its run.break_glass.open
// row. A run that is not one writes nothing new.
func (s *Server) stampBreakGlass(ctx context.Context, runID uuid.UUID, actorType types.ActorType, actor string, data map[string]any) {
	reason := breakGlassReason(ctx)
	if reason == "" {
		return
	}
	data["break_glass"], data["break_glass_reason"] = true, reason
	s.recordAudit(ctx, s.auditEvent(&runID, actorType, actor, "run.break_glass.open", runID.String(), "success",
		mustJSON(map[string]any{"reason": reason})))
}
