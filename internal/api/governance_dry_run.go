// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// POST /governance/dry-run for the policy tree: what a unit edit or a membership move would change,
// person by person, computed by applying the write in a transaction that is rolled back. The boundary
// target is boundary.go's.
package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The dry-run targets. A body with no target is a boundary dry run, as every body was before.
const (
	dryRunTargetBoundary       = "boundary"
	dryRunTargetUnit           = "unit"
	dryRunTargetMembershipMove = "membership_move"
)

// dryRunTarget is the one field every dry-run body may carry.
type dryRunTarget struct {
	Target string `json:"target"`
}

// unitDryRunRequest is a unit target: the unit write body (POST and PUT /governance/units) and the
// unit's id (none: a new unit).
type unitDryRunRequest struct {
	dryRunTarget
	ID uuid.UUID `json:"id"`
	governanceUnitRequest
}

// membershipMoveDryRunRequest is a membership_move target: PUT /governance/memberships/{id}'s body
// and the membership's id.
type membershipMoveDryRunRequest struct {
	dryRunTarget
	ID     uuid.UUID `json:"id"`
	UnitID uuid.UUID `json:"unit_id"`
}

// treeDryRunReport is a unit or membership_move dry run's answer: each membership whose context's
// walls would change or that would move, and the live runs in a unit whose walls change or in the
// unit a moved membership leaves.
type treeDryRunReport struct {
	Target   string             `json:"target"`
	People   []treeDryRunPerson `json:"people"`
	LiveRuns []uuid.UUID        `json:"live_runs"`
	// Approvers is who could decide the write were it held, the caller left out (approversFor).
	Approvers []changeApprover `json:"approvers"`
	// Activates lists the units a legacy membership move or a unit rename may make someone's context,
	// Vacates the units it may take someone out of (H3).
	Activates []unitActivation `json:"activates,omitempty"`
	Vacates   []unitActivation `json:"vacates,omitempty"`
	// liveRunRows are the runs LiveRuns names, in its order, for a reader that shows more than the id
	// (a held change's impact). Never served by the dry run.
	liveRunRows []types.AgentRun `json:"-"`
}

// treeDryRunPerson is one membership, the context it is (from_unit) and would be (unit), and the knobs
// that differ between the two contexts' walls. Error names a context that would not compose.
type treeDryRunPerson struct {
	MembershipID uuid.UUID                   `json:"membership_id"`
	SubjectType  types.CapabilitySubjectType `json:"subject_type"`
	Subject      string                      `json:"subject"`
	FromUnitID   uuid.UUID                   `json:"from_unit_id"`
	FromUnitName string                      `json:"from_unit_name"`
	UnitID       uuid.UUID                   `json:"unit_id"`
	UnitName     string                      `json:"unit_name"`
	Changes      []boundaryChange            `json:"changes"`
	Error        string                      `json:"error,omitempty"`
}

// treeDryRun answers a unit or membership_move body; boundary.go's handler hands it every target but
// the boundary.
func (s *Server) treeDryRun(w http.ResponseWriter, r *http.Request, target string, raw []byte) {
	var apply func(q store.Querier) error
	// touched is the units an approver of the write would have to govern (unitChangeScope's rule), from
	// the states either side of it; none means only a security admin could decide it. strict is
	// unitChangeScope's: a unit's own update needs an approver strictly above every unit it touches.
	var touched func(before, after treeSnapshot) (units []uuid.UUID, strict bool)
	var shift legacyShift
	switch target {
	case dryRunTargetUnit:
		var req unitDryRunRequest
		if msg := strictJSON(raw, &req); msg != "" {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, msg)
			return
		}
		req.keepsSecrets = s.specReadTierFor(r.Context()) == specReadMember
		unit, msg := finishGovernanceUnitRequest(req.governanceUnitRequest)
		if msg != "" {
			writeErrorReason(w, http.StatusBadRequest, repoURLMsgReason(msg, reasonGovernanceUnitRequestInvalid), msg)
			return
		}
		if msg := unit.parseComposition(); msg != "" {
			writeErrorReason(w, http.StatusBadRequest, reasonGovernanceOverlayInvalid, msg)
			return
		}
		if msg := s.unitRequiredSignersRefusal(r.Context(), nil, unit); msg != "" {
			writeErrorReason(w, http.StatusBadRequest, reasonGovernanceUnitRequestInvalid, msg)
			return
		}
		limit, err := s.unitDepthLimit(r.Context())
		if err != nil {
			writeServerError(w, r, "governance dry run", err)
			return
		}
		id, status := req.ID, http.StatusOK
		if id == uuid.Nil {
			id, status = uuid.New(), http.StatusCreated
		}
		if s.isUnitAdminCaller(r.Context()) && !s.unitWritePrecheck(w, r, id, status, unit) {
			return
		}
		apply = func(q store.Querier) (err error) {
			shift, err = s.applyUnitWriteQ(r, q, id, status, unit, limit)
			return err
		}
		touched = func(before, after treeSnapshot) ([]uuid.UUID, bool) {
			was, existed := unitsByID(before.units)[id]
			if existed && s.securityOnlyRoot(r.Context(), id) { // as changeApprovers: an envelope's root is security's
				return nil, false
			}
			now := unitsByID(after.units)[id]
			units := []uuid.UUID{}
			if existed {
				units = append(units, id)
				for _, a := range slices.Concat(shift.activates, shift.vacates) {
					units = append(units, a.UnitID)
				}
				if sameJSON(was.ParentID, now.ParentID) {
					return units, true
				}
			}
			if now.ParentID == nil {
				return nil, false
			}
			return append(units, *now.ParentID), existed
		}
	case dryRunTargetMembershipMove:
		var req membershipMoveDryRunRequest
		if msg := strictJSON(raw, &req); msg != "" {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, msg)
			return
		}
		apply = func(q store.Querier) error {
			if row, err := store.GetGovernanceMembershipQ(r.Context(), q, req.ID, false); err == nil {
				if err := s.requireUnitScopeQ(r.Context(), q, false, row.UnitID, req.UnitID); err != nil {
					return err
				}
				if shift, err = moveShiftQ(r.Context(), q, row, req.UnitID); err != nil {
					return err
				}
			}
			_, _, err := moveMembershipQ(r.Context(), q, req.ID, req.UnitID)
			return err
		}
		touched = func(before, _ treeSnapshot) ([]uuid.UUID, bool) {
			return moveTouched(before, req.ID, req.UnitID, shift), false
		}
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody,
			fmt.Sprintf("target: %q is not a dry-run target — use boundary, unit or membership_move", target))
		return
	}
	before, after, in, err := s.treeReplay(r.Context(), apply)
	if s.answerOutsideScope(w, r, "governance.dry_run", err) || writeMembershipTreeError(w, r, "governance dry run", err) {
		return
	}
	report, err := s.treeEffect(r.Context(), before, after, in)
	if err != nil {
		writeServerError(w, r, "governance dry run", err)
		return
	}
	report.Target = target
	report.Approvers = []changeApprover{{Kind: "security"}}
	if units, strict := touched(before, after); len(units) > 0 {
		report.Approvers = s.approversFor(r.Context(), units, strict, principalFromRequest(r), oidcEmailFromContext(r.Context()))
	}
	report.Activates, report.Vacates = shift.activates, shift.vacates
	writeJSON(w, http.StatusOK, report)
}

// moveTouched is the units an approver of membership id's move to unit to would have to govern
// (unitChangeScope's rule): its unit, unit to and the units shift, the move's legacy shift, activates
// or vacates; none for a membership that is not there.
func moveTouched(before treeSnapshot, id, to uuid.UUID, shift legacyShift) []uuid.UUID {
	i := slices.IndexFunc(before.memberships, func(m types.GovernanceMembership) bool { return m.ID == id })
	if i < 0 {
		return nil
	}
	units := []uuid.UUID{before.memberships[i].UnitID, to}
	for _, a := range slices.Concat(shift.activates, shift.vacates) {
		units = append(units, a.UnitID)
	}
	return units
}

// strictJSON decodes raw into dst as decodeStrict decodes a body, returning the message it would.
func strictJSON(raw []byte, dst any) string {
	if err := types.DecodeOneJSON(bytes.NewReader(raw), dst, true); err != nil {
		return "invalid JSON body: " + err.Error()
	}
	return ""
}

// applyUnitWriteQ applies a unit write on q with the refusals and the build of the write itself
// (writeGovernanceUnit) and of its approval (applyUnitChange): the Default unit's 409, the expected_updated_at
// precondition (unitStaleRefusal), the PUT-create rule, buildGovernanceUnit and WriteGovernanceUnitQ. shift is a rename's legacy shift
// (unitRenameShiftQ), read before the write.
func (s *Server) applyUnitWriteQ(r *http.Request, q store.Querier, id uuid.UUID, status int, req governanceUnitRequest, limit int) (shift legacyShift, err error) {
	if refusal := defaultUnitWriteRefusal(id); refusal != nil {
		return shift, refusal
	}
	b, err := s.boundaryQ(r.Context(), q)
	if err != nil {
		return shift, err
	}
	_, err = store.WriteGovernanceUnitQ(r.Context(), q, id, s.scopedUnitBuild(r.Context(), q, id, func(all []types.GovernanceUnit, _ []types.GovernanceMembership) (types.GovernanceUnit, error) {
		// The PUT's own precondition, first as there: a version that is no longer the unit's previews the 409 the write
		// answers, never a write over a newer save or a deleted unit created again.
		if refusal := unitStaleRefusal(req.ExpectedUpdatedAt, status == http.StatusOK, all, id); refusal != nil {
			return types.GovernanceUnit{}, refusal
		}
		if err := s.unitPutCreateRefusal(r.Context(), q, unitPutCreatesAtID(id, status, all), id); err != nil {
			return types.GovernanceUnit{}, err
		}
		kept, err := s.keepSecretRefs(r.Context(), id, req, all)
		if err != nil {
			return types.GovernanceUnit{}, err
		}
		p, _, _, err := s.buildGovernanceUnit(principalFromRequest(r), s.isOperator(r.Context()), id, kept, all, b, limit)
		err = s.checkDeciderLockWrite(r.Context(), q, err, p, all)
		if err == nil {
			shift, err = unitRenameShiftQ(r.Context(), q, all, id, p.Name)
		}
		return p, err
	}))
	if errors.Is(err, store.ErrConflict) {
		return shift, writeRefusal(http.StatusConflict, reasonGovernanceUnitNameConflict, "a governance profile named %q already exists", req.Name)
	}
	return shift, err
}

// treeSnapshot is the unit tree and its memberships as one transaction reads them.
type treeSnapshot struct {
	units       []types.GovernanceUnit
	memberships []types.GovernanceMembership
}

// wallInputs is what snapshotWalls resolves a tree against besides the tree: the configured depth
// limit and the boundary. Both sides of one comparison resolve against a single read of them, so a
// depth or boundary write landing between the two sides never reads as the compared write's effect.
type wallInputs struct {
	limit    int
	boundary types.Boundary
}

// wallInputsQ reads the depth limit and the boundary on q.
func (s *Server) wallInputsQ(ctx context.Context, q store.Querier) (wallInputs, error) {
	limit, err := unitDepthLimitQ(ctx, q)
	if err != nil {
		return wallInputs{}, err
	}
	b, err := s.boundaryQ(ctx, q)
	return wallInputs{limit: limit, boundary: b}, err
}

// treeDryRunPause is a test seam: it runs with "replay" between the first tree read and the replayed
// write, and with "walls" between resolving the two sides of a comparison.
var treeDryRunPause = func(string) {}

// treeReplay reads the tree, runs apply on the same transaction, reads the tree again, and rolls it
// all back. The governance graph lock is taken before the first read and held to the rollback (graph
// lock first, then whatever apply takes, the order every graph writer takes them in), so no other
// write to the tree lands between the two reads and shows as apply's effect. in is read under the
// lock too, once, for treeEffect to resolve both sides with.
func (s *Server) treeReplay(ctx context.Context, apply func(q store.Querier) error) (before, after treeSnapshot, in wallInputs, err error) {
	err = s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) (err error) {
		if err = store.LockGovernanceGraph(ctx, q); err != nil {
			return err
		}
		if in, err = s.wallInputsQ(ctx, q); err != nil {
			return err
		}
		if before, err = readTreeSnapshot(ctx, q); err != nil {
			return err
		}
		treeDryRunPause("replay")
		if err = apply(q); err != nil {
			return err
		}
		after, err = readTreeSnapshot(ctx, q)
		return err
	})
	return before, after, in, err
}

func readTreeSnapshot(ctx context.Context, q store.Querier) (treeSnapshot, error) {
	units, err := store.ListGovernanceUnitsQ(ctx, q)
	if err != nil {
		return treeSnapshot{}, err
	}
	ms, err := store.ListGovernanceMembershipsQ(ctx, q)
	return treeSnapshot{units: units, memberships: ms}, err
}

// unitWalls is one context's walls as a run in it resolves them, or the error it resolves to.
type unitWalls struct {
	spec   types.RunPolicySpec
	limits types.GovernanceLimits
	err    string
}

// snapshotWalls resolves every unit of snap as the context resolve does once it has picked the unit:
// the Default unit is the deployment ceiling, any other unit its path composed from the top
// (composeAll, the composition GET /governance shows), then ceilingFromUnit and the boundary. The
// depth limit and the boundary are in's, never read here.
func (s *Server) snapshotWalls(ctx context.Context, snap treeSnapshot, in wallInputs) map[uuid.UUID]unitWalls {
	ctx = withDisplayRead(ctx)
	deployment := governanceCeiling{Spec: s.cfg.DefaultPolicy.Clone(), MemberDefault: s.memberDefaultFor(s.cfg.DefaultPolicy.Resources)}
	out := map[uuid.UUID]unitWalls{}
	for _, res := range s.composeAll(snap.units, in.limit) {
		c := deployment
		var err error
		if res.Row.ID != store.DefaultUnitID {
			c, err = s.ceilingFromUnit(ctx, res.Resolved, res.Err, deployment)
		}
		if err == nil {
			c, err = boundCeiling(in.boundary, c)
		}
		if err != nil {
			out[res.Row.ID] = unitWalls{err: adminResolveError(err)}
			continue
		}
		out[res.Row.ID] = unitWalls{spec: redactSpecForRead(c.Spec, s.specReadTierFor(ctx)), limits: c.Limits}
	}
	return out
}

// wallChanges is the knobs that differ between two contexts' walls: the policy's, then every limit.
func wallChanges(b, a unitWalls) []boundaryChange {
	out := boundaryChanges(b.spec, a.spec, types.GovernanceLimits{}, types.GovernanceLimits{})
	var bl, al any
	roundTripJSON(b.limits, &bl)
	roundTripJSON(a.limits, &al)
	for _, p := range changedPaths(b.limits, a.limits) {
		out = append(out, boundaryChange{Knob: "limits." + p, Before: jsonAt(bl, p), After: jsonAt(al, p)})
	}
	if out == nil {
		out = []boundaryChange{}
	}
	return out
}

// jsonAt is the value at a dotted path of a decoded JSON value, nil where there is none.
func jsonAt(v any, path string) any {
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// treeEffect is what a write that turned before into after changes: the per-membership report and the
// live runs it touches. The dry run computes it over the rolled-back write; it is the same function
// over the states either side of an applied write. Both sides resolve against in (treeReplay's).
func (s *Server) treeEffect(ctx context.Context, before, after treeSnapshot, in wallInputs) (treeDryRunReport, error) {
	bw := s.snapshotWalls(ctx, before, in)
	treeDryRunPause("walls")
	aw := s.snapshotWalls(ctx, after, in)
	// Each side names a unit as that side has it: after a rename, from_unit_name is the old name and unit_name the new.
	beforeNames, afterNames := map[uuid.UUID]string{}, map[uuid.UUID]string{}
	for _, u := range before.units {
		beforeNames[u.ID] = u.Name
	}
	for _, u := range after.units {
		afterNames[u.ID] = u.Name
	}
	wallsChanged := map[uuid.UUID]bool{}
	for id, b := range bw {
		if a, ok := aw[id]; ok && (b.err != a.err || len(wallChanges(b, a)) > 0) {
			wallsChanged[id] = true
		}
	}
	was := map[uuid.UUID]types.GovernanceMembership{}
	for _, m := range before.memberships {
		was[m.ID] = m
	}
	report := treeDryRunReport{People: []treeDryRunPerson{}, LiveRuns: []uuid.UUID{}}
	left := map[uuid.UUID][]types.GovernanceMembership{} // the unit a moved membership leaves → the membership
	for _, m := range after.memberships {
		prev, ok := was[m.ID]
		if !ok {
			continue
		}
		b, a := bw[prev.UnitID], aw[m.UnitID]
		changes := wallChanges(b, a)
		if prev.UnitID == m.UnitID && b.err == a.err && len(changes) == 0 {
			continue
		}
		if prev.UnitID != m.UnitID {
			left[prev.UnitID] = append(left[prev.UnitID], m)
		}
		report.People = append(report.People, treeDryRunPerson{
			MembershipID: m.ID, SubjectType: m.SubjectType, Subject: m.Subject,
			FromUnitID: prev.UnitID, FromUnitName: beforeNames[prev.UnitID], UnitID: m.UnitID, UnitName: afterNames[m.UnitID],
			Changes: changes, Error: a.err,
		})
	}
	if len(wallsChanged) == 0 && len(left) == 0 {
		return report, nil
	}
	runs, err := s.liveRuns(ctx)
	if err != nil {
		return treeDryRunReport{}, err
	}
	for _, run := range runs {
		if run.UnitID == nil {
			continue
		}
		hit := wallsChanged[*run.UnitID]
		if !hit {
			if hit, err = s.leftBy(ctx, left[*run.UnitID], run); err != nil {
				return treeDryRunReport{}, err
			}
		}
		if hit {
			report.LiveRuns = append(report.LiveRuns, run.ID)
			report.liveRunRows = append(report.liveRunRows, run)
		}
	}
	return report, nil
}

// leftBy reports whether run may be its owner's under one of the memberships that leave its unit: a
// user membership names its owner by their sub or by an alias the identity directory holds for them (a
// sign-in email), and any other kind may match them. The run records only the sub, so the aliases are
// read from the directory, and only when no membership has matched by then.
func (s *Server) leftBy(ctx context.Context, moved []types.GovernanceMembership, run types.AgentRun) (bool, error) {
	var aliases []string
	read := false
	for _, m := range moved {
		if m.SubjectType != types.CapabilitySubjectUser || m.Subject == run.CreatedBy ||
			m.Subject == types.CanonicalUserSubject(run.CreatedBy) {
			return true, nil
		}
		if pe, ok := s.cfg.Store.(store.PersonErasureStore); ok && !read {
			var err error
			if aliases, err = pe.PrincipalAliases(ctx, run.CreatedBy); err != nil {
				return false, err
			}
			read = true
		}
		if slices.Contains(aliases, types.CanonicalUserSubject(m.Subject)) {
			return true, nil
		}
	}
	return false, nil
}
