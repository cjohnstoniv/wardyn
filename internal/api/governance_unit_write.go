// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The governance-profile write door: POST/PUT/DELETE /governance/units. A profile is standalone
// (a whole ceiling) or composed (a base plus an overlay that can only narrow it, migration 0125).
// Every write decides its row inside one store transaction under the profile-graph lock
// (store.WriteGovernanceUnit), from the graph as that transaction reads it, so concurrent writes
// cannot together make a cycle or a path deeper than the maximum unit depth.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// governanceUnitRequest is the POST/PUT body. ID/CreatedAt/UpdatedAt/
// CreatedBy are never accepted from the wire: the id comes from the path (PUT)
// or the server (POST), and provenance is always server-assigned — the same
// rule grantWriteRequest states for capability grants.
//
// The optional members stay raw so absent, null and {} stay distinguishable (an older client that
// does not know a member leaves it out, and that must keep the stored value, never clear it):
// decode parses each into the unexported fields beside it.
type governanceUnitRequest struct {
	Name          string                 `json:"name"`
	Ceiling       types.RunPolicySpec    `json:"ceiling"`
	Limits        types.GovernanceLimits `json:"limits"`
	Contact       json.RawMessage        `json:"contact"`
	ParentID      json.RawMessage        `json:"parent_id"`
	Overlay       json.RawMessage        `json:"overlay"`
	OverlayLimits json.RawMessage        `json:"overlay_limits"`
	// Mode is own_walls or pass_through (the parent's walls exactly). Absent keeps the stored mode
	// on a PUT and is own_walls on a POST.
	Mode string `json:"mode,omitempty"`
	// LockedKnobs replaces the unit's locks (governance_locks.go) when present; absent or null keeps
	// them, so a client that does not know the field never unlocks a knob.
	LockedKnobs *[]string `json:"locked_knobs,omitempty"`
	// ExpectedUpdatedAt is the unit's updated_at as the caller read it. A PUT naming one is refused (409
	// governance_unit_stale) when the stored unit was saved since, so a save from an older read cannot put back what a
	// later save changed. Absent, nothing is compared: an older client keeps today's last-write-wins PUT. The echoed
	// updated_at below is not this: a client that GETs a unit and PUTs it back sends that one without meaning it.
	ExpectedUpdatedAt *time.Time `json:"expected_updated_at,omitempty"`
	// unitReadOnly takes the fields GET /governance returns that a write never sets, so a client can GET a
	// unit, change one field and PUT the rest back. The path names the unit and the server stamps the
	// rest, so each is ignored.
	unitReadOnly

	contact    *policyref.Contact
	contactSet bool
	comp       compositionRequest
	// keepsSecrets: the write is served at the member tier, so keepSecretRefs puts back what that
	// tier's read hid before the ceiling is judged in full.
	keepsSecrets bool
}

// unitReadOnly is the server-set fields of a unit as GET /governance shows it (governanceUnitView).
type unitReadOnly struct {
	ID             json.RawMessage `json:"id,omitempty"`
	CreatedAt      json.RawMessage `json:"created_at,omitempty"`
	UpdatedAt      json.RawMessage `json:"updated_at,omitempty"`
	CreatedBy      json.RawMessage `json:"created_by,omitempty"`
	Kind           json.RawMessage `json:"kind,omitempty"`
	Depth          json.RawMessage `json:"depth,omitempty"`
	Effective      json.RawMessage `json:"effective,omitempty"`
	People         json.RawMessage `json:"people,omitempty"`
	PathProvenance json.RawMessage `json:"path_provenance,omitempty"`
}

// compositionRequest is the parsed composition members. Each pair is (set, value): not set keeps the
// stored value on a PUT (NULL on a POST), and set with a nil value is the explicit null.
type compositionRequest struct {
	baseSet       bool
	base          *uuid.UUID
	overlaySet    bool
	overlay       *types.CeilingOverlay
	limitsSet     bool
	overlayLimits *types.LimitsOverlay
}

// governanceUnitResponse carries the saved profile plus any OMISSION
// warnings. Warnings are advisory by design and never a refusal: a standalone profile is authored
// from scratch, so "the deployment default carries a denied domain you
// did not" is information an author needs, not an error. A composed profile inherits
// instead of omitting, so it gets only what resolving it says.
type governanceUnitResponse struct {
	Unit     governanceUnitView `json:"unit"`
	Warnings []string           `json:"warnings,omitempty"`
}

// governanceUnitView is a stored profile beside what composing it gives. ceiling and limits stay
// exactly as stored ({} for a composed row); effective is what binds. Admin surfaces only: the base's
// name and overlay never reach a member.
type governanceUnitView struct {
	types.GovernanceUnit
	Effective governanceEffective `json:"effective"`
	// People counts, on GET /governance, the membership subjects (a user, a group, a user type or
	// everyone) in this unit or a unit below it. Absent for the Default unit, whose people hold no rows.
	People *int `json:"people,omitempty"`
	// PathProvenance is, on GET /governance only, POST /governance/check's path_provenance for a
	// person homed in this unit (contextWalls). Absent on the unit write responses, to a caller below
	// the security tier (a unit admin), and when the unit has no effective walls.
	PathProvenance knobProvenance `json:"path_provenance,omitempty"`
}

// governanceEffective is a profile's composed content. Warnings and Error carry base-level detail
// and so stay on the admin surfaces; Error is set (and the content empty) when the chain cannot be
// composed.
type governanceEffective struct {
	Ceiling  types.RunPolicySpec    `json:"ceiling"`
	Limits   types.GovernanceLimits `json:"limits"`
	Warnings []string               `json:"warnings,omitempty"`
	Error    string                 `json:"error,omitempty"`
}

// newUnitView pairs a stored profile with its resolution for an admin response read at tier. The
// effective ceiling and the overlay go through the same redaction the stored ceiling does.
func newUnitView(row types.GovernanceUnit, res *ResolvedUnit, err error, tier specReadTier) governanceUnitView {
	row.Ceiling = redactSpecForRead(row.Ceiling, tier)
	row.Overlay = redactOverlayForRead(row.Overlay, tier)
	v := governanceUnitView{GovernanceUnit: row}
	switch {
	case err != nil:
		v.Effective.Error = adminResolveError(err)
	case res != nil:
		v.Effective = governanceEffective{
			Ceiling: redactSpecForRead(res.Ceiling, tier), Limits: res.Limits, Warnings: res.AdminWarnings,
		}
	}
	return v
}

// adminResolveError is why a profile has no effective content, in the words an administrator needs
// (the unsatisfiable detail names the profile that failed).
func adminResolveError(err error) string {
	if u, ok := isOverlayUnsatisfiable(err); ok {
		return u.Detail
	}
	return err.Error()
}

// unitWriteError is a refusal the write decided, carried out of the store transaction.
type unitWriteError struct {
	status int
	reason string
	msg    string
}

func (e *unitWriteError) Error() string { return e.reason + ": " + e.msg }

func writeRefusal(status int, reason, format string, args ...any) *unitWriteError {
	return &unitWriteError{status: status, reason: reason, msg: fmt.Sprintf(format, args...)}
}

// decodeGovernanceUnitRequest decodes, normalizes and validates a profile
// write body, returning a human-readable message the caller surfaces as 400.
//
// Three gates, in order: strict decoding (an unknown field is a typo that must
// not silently widen behaviour — the LoadPolicySpec discipline); a real name
// (it is the UNIQUE handle and the resolver's tie-break, so blank is not a
// profile); and validatePolicySpec over a ceiling that says anything, which is the SAME
// validation a stored run_policies spec gets — a governance ceiling is a
// RunPolicySpec and must never be held to a weaker standard than a policy that
// merely gets clamped against one. An EMPTY ceiling is not judged here: a composed row stores one
// (its policy is the overlay), and an older client sends it back unchanged. A standalone row's empty
// ceiling is refused by buildGovernanceUnit, which knows which kind of row it is writing.
func decodeGovernanceUnitRequest(w http.ResponseWriter, r *http.Request) (governanceUnitRequest, string) {
	return decodeGovernanceUnitRequestKeeping(w, r, false)
}

// decodeGovernanceUnitRequestKeeping is decodeGovernanceUnitRequest for a write that, when keepsSecrets,
// puts back the secret refs and names a member-tier read hid (keepSecretRefs).
func decodeGovernanceUnitRequestKeeping(w http.ResponseWriter, r *http.Request, keepsSecrets bool) (governanceUnitRequest, string) {
	var req governanceUnitRequest
	if msg := decodeStrictMsg(w, r, &req); msg != "" {
		return governanceUnitRequest{}, msg
	}
	req.keepsSecrets = keepsSecrets
	return finishGovernanceUnitRequest(req)
}

// finishGovernanceUnitRequest is the validation a decoded profile body gets: the part of
// decodeGovernanceUnitRequest after the bytes are read, so a held change's payload is judged by
// the same rules when it is replayed on approval.
func finishGovernanceUnitRequest(req governanceUnitRequest) (governanceUnitRequest, string) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return governanceUnitRequest{}, "name is required"
	}
	if len(req.Name) > maxGovernanceUnitNameLen || !controlCharFree(req.Name) {
		return governanceUnitRequest{}, "name is invalid"
	}
	if !reflect.DeepEqual(req.Ceiling, types.RunPolicySpec{}) {
		// A kept mount's sentinel source is not a path: buildGovernanceUnit puts the stored one back
		// and judges the result. On a write that keeps secrets (keepSecretRefs), the same holds for a
		// grant read without its secret ref and for a names count.
		spec := withoutKeptMounts(req.Ceiling)
		if req.keepsSecrets {
			spec = withoutKeptSecrets(spec)
		}
		// The api_key approval rule is judged by buildGovernanceUnit against the stored row, which a
		// decode cannot see; every write, dry run and replay of a standalone ceiling reaches it.
		if err := validateAuthoredSpecBase(spec); err != nil {
			return governanceUnitRequest{}, "invalid ceiling: " + err.Error()
		}
	}
	// The limits get their own write boundary, matching the sibling ORG block's
	// identical shape (validateStorageProviders, providers400Negative). Nothing downstream
	// mis-enforces a negative — every reader treats <= 0 as unlimited — but this is
	// the door the console's own nonNegativeInt does not cover, and a stored -5
	// renders on the profile editor as a cap that binds nothing. 0 stays
	// unlimited/unset on all three.
	if msg := governanceLimitsRefusal(req.Limits); msg != "" {
		return governanceUnitRequest{}, msg
	}
	var contactMsg string
	if req.contact, req.contactSet, contactMsg = parseProfileContact(req.Contact); contactMsg != "" {
		return governanceUnitRequest{}, contactMsg
	}
	if req.Mode != "" && req.Mode != types.UnitModeOwnWalls && req.Mode != types.UnitModePassThrough {
		return governanceUnitRequest{}, fmt.Sprintf("mode: %q is not a unit mode — use own_walls or pass_through", req.Mode)
	}
	return req, ""
}

// passThroughTopLevelMsg refuses a pass-through unit with no parent of its own.
const passThroughTopLevelMsg = "A top-level unit that adds no limits would pass everything through; give it a parent or its own walls"

// parseComposition reads the three composition members. A message is the 400
// governance_overlay_invalid; the overlay is decoded strictly, so an unknown key is refused rather
// than ignored as a narrowing that never happened.
func (req *governanceUnitRequest) parseComposition() string {
	if raw := req.ParentID; len(raw) > 0 {
		req.comp.baseSet = true
		if string(raw) != "null" {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return "parent_id: must be a profile id or null"
			}
			id, err := uuid.Parse(s)
			if err != nil || id == uuid.Nil {
				return "parent_id: not a profile id"
			}
			req.comp.base = &id
		}
	}
	if raw := req.Overlay; len(raw) > 0 {
		req.comp.overlaySet = true
		if string(raw) != "null" {
			o, err := types.DecodeCeilingOverlay(raw)
			if err != nil {
				return "invalid overlay: " + err.Error()
			}
			req.comp.overlay = &o
		}
	}
	if raw := req.OverlayLimits; len(raw) > 0 {
		req.comp.limitsSet = true
		if string(raw) != "null" {
			l, err := types.DecodeLimitsOverlay(raw)
			if err != nil {
				return "invalid overlay_limits: " + err.Error()
			}
			req.comp.overlayLimits = &l
		}
	}
	return ""
}

// writeUnit is the write for a security caller. Its build is handed the write's transaction, so a read it
// makes sees the graph lock's state and takes no second connection while this one is held; a store with no
// governance transaction (a test double) writes through WriteGovernanceUnit with none. The build judges
// "applies without a second human" by the caller's tier, not by whether it was handed a transaction.
func (s *Server) writeUnit(ctx context.Context, id uuid.UUID, build func(store.Querier) store.GovernanceUnitBuild) (types.GovernanceUnit, error) {
	var out types.GovernanceUnit
	err := s.writeGovernance(ctx, func(q store.Querier) (err error) {
		out, err = store.WriteGovernanceUnitQ(ctx, q, id, build(q))
		return err
	})
	if errors.Is(err, errGovernanceTxUnsupported) {
		return s.cfg.Store.WriteGovernanceUnit(ctx, id, build(nil))
	}
	return out, err
}

// unitWriteApplies reports whether a write build accepted applies without a second human: the
// exemption (unitWriteExempt) judged on the assignments the write commits beside, and for a unit
// admin's write, whose transaction q is handed in, no rename that changes whose legacy row wins
// (unitRenameShiftQ, H3), since the unit it hands a person may be outside their units. A security
// caller's write (q nil) is judged by the exemption alone. A unit admin's exemption reads the envelopes
// (envelopeExempt) on q, the connection this goroutine already holds, not on a second one. A write it
// holds comes with its review (unitWriteVerdict), a rename's shift named as one.
func (s *Server) unitWriteApplies(ctx context.Context, q store.Querier, all []types.GovernanceUnit, assignments []types.GovernanceMembership,
	p types.GovernanceUnit, res *ResolvedUnit) (bool, *changeReview, error) {
	if q != nil {
		ctx = withUnitScopeTx(ctx, q)
	}
	exempt, review := s.unitWriteVerdict(withGovernanceMemberships(ctx, assignments), all, p, res)
	if !exempt || q == nil {
		return exempt, review, nil
	}
	shift, err := unitRenameShiftQ(ctx, q, all, p.ID, p.Name)
	if applies := len(shift.activates)+len(shift.vacates) == 0; applies || err != nil {
		return applies, nil, err
	}
	return false, s.unitWriteReview(withGovernanceMemberships(ctx, assignments), all, p, res, heldRename), nil
}

// writeGovernanceUnit is the shared body of POST and PUT: build the row under the graph lock,
// persist, audit, and answer with the saved row plus warnings. id is the row to write (a fresh one
// for POST, the path's for PUT) and status the success code.
//
// With WARDYN_GOVERNANCE_SECOND_HUMAN on, a human's write is decoded and built exactly as above and
// then, unless the build proves it narrowing (unitWriteExempt), held for approval instead of
// stored: the same transaction that would have stored it is abandoned and the change is proposed.
func (s *Server) writeGovernanceUnit(w http.ResponseWriter, r *http.Request, id uuid.UUID, status int) {
	mode, ok := s.unitWriteMode(w, r)
	if !ok {
		return
	}
	req, msg := decodeGovernanceUnitRequestKeeping(w, r, s.specReadTierFor(r.Context()) == specReadMember)
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, repoURLMsgReason(msg, reasonGovernanceUnitRequestInvalid), msg)
		return
	}
	if msg := req.parseComposition(); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernanceOverlayInvalid, msg)
		return
	}
	if msg := s.unitRequiredSignersRefusal(r.Context(), req); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernanceUnitRequestInvalid, msg)
		return
	}
	write, unitAdmin := s.writeUnit, s.isUnitAdminCaller(r.Context())
	if unitAdmin {
		if !s.unitWritePrecheck(w, r, id, status, req) {
			return
		}
		write = s.writeUnitInScope
	}
	// The site-config lock: a PUT /site-config lowering governance_max_depth checks the deepest path
	// and saves under it, so this write reads the limit and stores its path either wholly before or
	// wholly after that change.
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	limit, err := s.unitDepthLimit(r.Context())
	if err != nil {
		writeServerError(w, r, "write governance profile", err)
		return
	}
	// The boundary's locks, read before the write's transaction: they bind only in hard_limits, and
	// the boundary's walls meet every run whatever a unit states.
	b, err := s.governanceBoundary(r.Context())
	if err != nil {
		writeServerError(w, r, "write governance profile", err)
		return
	}
	var effective *ResolvedUnit
	var held *heldUnitWrite
	putCreates, created := false, false
	createdBy := principalFromRequest(r)
	heldReq := req
	saved, err := write(r.Context(), id, func(q store.Querier) store.GovernanceUnitBuild {
		return func(all []types.GovernanceUnit, assignments []types.GovernanceMembership) (types.GovernanceUnit, error) {
			// A PUT naming the version it read needs the unit at that version, before anything else may create it.
			if refusal := unitStaleRefusal(req.ExpectedUpdatedAt, status == http.StatusOK, all, id); refusal != nil {
				return types.GovernanceUnit{}, refusal
			}
			putCreates = unitPutCreatesAtID(id, status, all)
			if refusal := s.unitPutCreateRefusal(putCreates); refusal != nil {
				return types.GovernanceUnit{}, refusal
			}
			kept, err := s.keepSecretRefs(r.Context(), id, req, all)
			if err != nil {
				return types.GovernanceUnit{}, err
			}
			heldReq = kept
			p, res, keep, err := s.buildGovernanceUnit(createdBy, s.isOperator(r.Context()), id, kept, all, b, limit)
			err = s.checkDeciderLockWrite(r.Context(), q, err, p, all)
			if err == nil {
				err = ruleUnitUIAppCallers(r.Context(), q, p)
			}
			effective = res
			// A unit admin's new unit is empty, so it binds nobody and applies directly (DESIGN-TREE §5.2).
			newUnit := !slices.ContainsFunc(all, func(x types.GovernanceUnit) bool { return x.ID == id })
			created = newUnit
			if err != nil || mode != govQueue || (unitAdmin && newUnit) {
				return p, err
			}
			appliesQ := q // only a unit admin's write is judged for a rename that shifts whose legacy row wins
			if !unitAdmin {
				appliesQ = nil
			}
			applies, review, err := s.unitWriteApplies(r.Context(), appliesQ, all, assignments, p, res)
			if err == nil && !applies {
				held = &heldUnitWrite{all: all, row: p, res: res, keep: keep, review: review}
				return p, errHoldForApproval
			}
			return p, err
		}
	})
	if held != nil && errors.Is(err, errHoldForApproval) {
		s.holdUnitWrite(w, r, id, heldReq, *held)
		return
	}
	var refusal *unitWriteError
	var tier *mountTierRefusal
	switch {
	case s.answerOutsideScope(w, r, "governance.unit", err):
		return
	case errors.As(err, &tier):
		s.refuse(w, r, tier.decision())
		return
	case errors.As(err, &refusal):
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
		return
	case errors.Is(err, store.ErrConflict):
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitNameConflict,
			fmt.Sprintf("a governance profile named %q already exists", req.Name))
		return
	case err != nil:
		writeServerError(w, r, "write governance profile", err)
		return
	}
	data := s.unitWriteSuccessData(r, id, saved, effective, unitAdmin, putCreates)
	// A save applied here makes no change record, so the mark rides this row alone. A new unit is a create, drafted
	// in a session with no id, as a held one is (holdUnitWrite).
	op := "update"
	if created {
		op = "create"
	}
	s.stampAssistantProvenance(r, data, govKindUnit, op, saved.ID.String())
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"governance.unit.write", saved.ID.String(), "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindUnit, saved.ID.String(), "success", nil)
	}
	warns := s.unitWriteWarnings(r.Context(), saved, effective)
	writeJSON(w, status, governanceUnitResponse{Unit: newUnitView(saved, effective, nil, s.specReadTierFor(r.Context())), Warnings: warns})
}

// unitWriteSuccessData is a stored write's governance.unit.write row data, with the unit admin's scope when one
// wrote it. A PUT that created the profile is logged here, before the row is recorded.
func (s *Server) unitWriteSuccessData(r *http.Request, id uuid.UUID, saved types.GovernanceUnit, effective *ResolvedUnit,
	unitAdmin, putCreates bool,
) map[string]any {
	data := unitWriteAuditData(saved, effective)
	if unitAdmin {
		data = unitScopeAudit(data, r, s.auditUnitScope(r.Context(), saved.ID, false))
	}
	if putCreates {
		// Only a PUT that created a profile is logged, and only now that the write stored it: a held, refused or
		// failed write created nothing.
		slog.InfoContext(r.Context(), "api: a PUT created a governance profile at the id it named; WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY would refuse it",
			"unit_id", id.String())
	}
	return data
}

// unitWriteWarnings are the saved write's answer warnings: the omissions of an uncomposed profile, the
// resolution's admin warnings, the rubric posture advisory and the Azure DevOps ceiling warnings, in that order.
func (s *Server) unitWriteWarnings(ctx context.Context, saved types.GovernanceUnit, effective *ResolvedUnit) []string {
	var warns []string
	if !saved.Composed() {
		warns = governanceOmissionWarnings(saved.Ceiling, s.cfg.DefaultPolicy, saved.Limits)
	}
	warns = append(warns, effective.AdminWarnings...)
	if posture := s.rubricPostureAdvisory(ctx, effective); posture != "" {
		warns = append(warns, posture)
	}
	return append(warns, s.governanceADOCeilingWarnings(ctx, effective)...)
}

// unitPutCreatesAtID reports a PUT (status 200) naming an id no profile in all holds: it would create a
// profile at the id it named.
func unitPutCreatesAtID(id uuid.UUID, status int, all []types.GovernanceUnit) bool {
	return status == http.StatusOK && !slices.ContainsFunc(all, func(p types.GovernanceUnit) bool { return p.ID == id })
}

// unitStaleMsg and unitGoneMsg are the 409 governance_unit_stale sentences: the unit was saved, or deleted, since the
// read the PUT names.
const (
	unitStaleMsg = "Someone saved this unit since you read it. Read it again, then make your change on what is there now."
	unitGoneMsg  = "Someone deleted this unit since you read it, so nothing was saved. Create it again if it is still needed."
)

// unitStaleRefusal refuses a PUT naming the updated_at it read unless the unit, as this transaction reads it under the
// graph lock, is stored at that version. A unit deleted since is refused too, so the compatible create at a PUT's id
// (Config.GovernanceUnitPutCreates) never brings back a unit someone deleted after the read; a PUT naming no version
// keeps that path. A POST is never compared: its id is new.
func unitStaleRefusal(expected *time.Time, put bool, all []types.GovernanceUnit, id uuid.UUID) *unitWriteError {
	if expected == nil || !put {
		return nil
	}
	i := slices.IndexFunc(all, func(u types.GovernanceUnit) bool { return u.ID == id })
	switch {
	case i < 0:
		return writeRefusal(http.StatusConflict, reasonGovernanceUnitStale, unitGoneMsg)
	case !all[i].UpdatedAt.Equal(*expected):
		return writeRefusal(http.StatusConflict, reasonGovernanceUnitStale, unitStaleMsg)
	}
	return nil
}

// unitPutCreateRefusal answers a PUT that would create at the id it named. A run keeps the id of the
// profile it was created under, so a profile created at a deleted one's id would govern that profile's
// runs: by default the PUT is a 404 and a new profile comes through POST, which mints its id. With
// Config.GovernanceUnitPutCreates the create goes through and is logged once it has stored.
func (s *Server) unitPutCreateRefusal(creates bool) *unitWriteError {
	if creates && !s.cfg.GovernanceUnitPutCreates {
		return &unitWriteError{status: http.StatusNotFound, reason: reasonGovernanceUnitNotFoundByID,
			msg: "governance profile not found; create a profile with POST /api/v1/governance/units"}
	}
	return nil
}

// unitWriteAuditData is the governance.unit.write row's data, shared by a direct write and an
// approved one.
func unitWriteAuditData(saved types.GovernanceUnit, effective *ResolvedUnit) map[string]any {
	contactFields, contactURL := contactAudit(saved.Contact)
	return map[string]any{
		"name": saved.Name,
		// The EFFECTIVE values: a composed row stores no raw ceiling or limits, and an allow-all
		// base reaches its children, so the row's own columns would record nothing.
		"min_confinement_class": effective.Ceiling.MinConfinementClass,
		"allow_all_egress":      effective.Ceiling.AllowAllEgress,
		"limits":                effective.Limits,
		"contact_fields":        contactFields,
		"contact_request_url":   contactURL,
		"parent_id":             saved.ParentID,
		"overlay_fields":        overlayFieldNames(saved),
		"locked_knobs":          nonNilStrings(saved.LockedKnobs),
	}
}

// overlayFieldNames is the names of the overlay members a composed row carries, never their values.
func overlayFieldNames(p types.GovernanceUnit) []string {
	names := []string{}
	if p.Overlay != nil {
		names = append(names, unitJSONKeys(p.Overlay)...)
	}
	if p.OverlayLimits != nil {
		names = append(names, unitJSONKeys(p.OverlayLimits)...)
	}
	slices.Sort(names)
	return names
}

func unitJSONKeys(v any) []string {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// composedFrom is the composition a write leaves on profile id, from the stored row (when one exists)
// and what the request said. Absent keeps the stored composition; null clears it (an older client
// that does not know the members therefore cannot flatten a profile).
func composedFrom(all []types.GovernanceUnit, id uuid.UUID, comp compositionRequest) (base *uuid.UUID, overlay *types.CeilingOverlay, limits *types.LimitsOverlay) {
	if i := slices.IndexFunc(all, func(x types.GovernanceUnit) bool { return x.ID == id }); i >= 0 {
		base, overlay, limits = all[i].ParentID, all[i].Overlay, all[i].OverlayLimits
	}
	if comp.overlaySet {
		if overlay = comp.overlay; overlay == nil {
			base, limits = nil, nil
		}
	}
	if comp.baseSet {
		base = comp.base
	}
	if comp.limitsSet {
		limits = comp.overlayLimits
	}
	return base, overlay, limits
}

// buildGovernanceUnit decides the row one write stores and what it resolves to, from every
// profile as the write transaction reads them (all). Anything it returns as *unitWriteError is a
// refusal the caller can fix; the row is stored only if it returns nil.
//
// super is whether the request being served is a super admin's (isOperator): the proposer's at a
// direct or held write, the approver's when a held write is applied. It decides what the mount guard
// (governance_mount_keep.go) admits, and keep is what that guard decided.
func (s *Server) buildGovernanceUnit(createdBy string, super bool, id uuid.UUID, req governanceUnitRequest,
	all []types.GovernanceUnit, b types.Boundary, limit int) (p types.GovernanceUnit, res *ResolvedUnit, keep mountKeep, err error) {
	if !super {
		defer func() { err = scrubMountSources(err, s.mountSourcesOf(all)) }()
	}
	p = types.GovernanceUnit{
		ID: id, Name: req.Name, CreatedBy: createdBy, Contact: req.contact, ContactSet: req.contactSet,
		Mode: cmp.Or(req.Mode, storedUnitMode(all, id)), LockedKnobs: unitsByID(all)[id].LockedKnobs,
	}
	if p.LockedKnobs, err = requestLockedKnobs(req, p.LockedKnobs); err != nil {
		return p, nil, keep, err
	}
	// UNIQUE(name) is judged here too, so a held create or rename is refused at proposal
	// and not left pending to fail at every approval.
	if slices.ContainsFunc(all, func(x types.GovernanceUnit) bool { return x.ID != id && x.Name == req.Name }) {
		return p, nil, keep, writeRefusal(http.StatusConflict, reasonGovernanceUnitNameConflict, "a governance profile named %q already exists", req.Name)
	}
	base, overlay, limits := composedFrom(all, id, req.comp)
	if base == nil && overlay != nil && defaultIsImpliedBase(all, id, p.Mode) {
		// Built on the deployment default with no base named: the Default unit is that base.
		base = &store.DefaultUnitID
	}
	if p.Mode == types.UnitModePassThrough {
		// Its parent's walls exactly: a parent of its own, and nothing it adds.
		if base == nil {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceUnitRequestInvalid, passThroughTopLevelMsg)
		}
		if (overlay != nil && !reflect.DeepEqual(*overlay, types.CeilingOverlay{})) || (limits != nil && !reflect.DeepEqual(*limits, types.LimitsOverlay{})) {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid,
				"a pass-through unit adds no limits of its own: send no overlay or overlay_limits, or make it own_walls")
		}
		overlay, limits = &types.CeilingOverlay{}, nil
	}
	switch {
	case overlay == nil && base != nil:
		return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "parent_id: a base needs an overlay (send overlay: {} for the base unchanged)")
	case overlay == nil && limits != nil:
		return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "overlay_limits: needs an overlay")
	}
	if overlay != nil {
		if !reflect.DeepEqual(req.Ceiling, types.RunPolicySpec{}) || !reflect.DeepEqual(req.Limits, types.GovernanceLimits{}) {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid,
				"a composed profile states its policy in overlay and overlay_limits: ceiling and limits must be empty")
		}
		// Only an overlay the request sent is judged: an absent one is the stored row's, unchanged.
		if req.comp.overlaySet && overlay.WorkspaceMounts != nil {
			// An empty host path is the author's 400 at every tier, judged before the keep step's tier
			// refusal, as the ceiling's is at decode (finishGovernanceUnitRequest).
			for i, m := range *overlay.WorkspaceMounts {
				if m.Source == "" {
					return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid,
						"invalid overlay: workspace_mounts[%d]: mount source is empty", i)
				}
			}
			out, held, sets, kerr := keepMounts("overlay.workspace_mounts", *overlay.WorkspaceMounts, s.storedOverlayMounts(all, id, base), super)
			if kerr != nil {
				return p, nil, keep, kerr
			}
			cp := *overlay
			cp.WorkspaceMounts, overlay = &out, &cp
			keep.overlay, keep.setsHostPath = &held, sets
		}
		p.ParentID, p.Overlay, p.OverlayLimits = base, overlay, limits
	} else {
		out, held, sets, kerr := keepMounts("ceiling.workspace_mounts", req.Ceiling.WorkspaceMounts, s.storedCeilingMounts(all, id), super)
		if kerr != nil {
			return p, nil, keep, kerr
		}
		req.Ceiling.WorkspaceMounts = out
		keep.ceiling, keep.setsHostPath = held, sets
		// A standalone row's ceiling is judged in full here, an empty one included (decode skips it).
		if err := validateAuthoredPolicySpecHolding(req.Ceiling, s.storedCeilingGrants(all, id)); err != nil {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, specRefusalReason(err, reasonGovernanceUnitRequestInvalid), "invalid ceiling: %v", err)
		}
		// The structural bound (governance_grantbound.go). A profile may narrow the
		// deployment's credential eligibility; it may never mint eligibility the
		// deployer never provisioned. Refused at write, and re-checked at resolve
		// time because Config.DefaultPolicy is env-borne and a redeploy that drops
		// a pairing must not leave old profiles serving it.
		if err := governanceGrantsWithinCeiling(req.Ceiling.EligibleGrants, s.cfg.DefaultPolicy.EligibleGrants); err != nil {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceCeilingInvalid, "invalid ceiling: %v", err)
		}
		if err := ceilingDuplicatePairing(req.Ceiling.EligibleGrants); err != nil {
			return p, nil, keep, writeRefusal(http.StatusBadRequest, reasonGovernanceCeilingInvalid, "invalid ceiling: %v", err)
		}
		p.Ceiling, p.Limits = req.Ceiling, req.Limits
	}
	p, res, err = s.checkLockedGraphWrite(p, all, b, limit)
	return p, res, keep, err
}

// defaultIsImpliedBase is whether a write of unit id in mode that names no base is built on the Default
// unit. An own-walls unit is (the console sends no parent). A pass-through unit is only when it already
// sits under Default (the console's no-op save): a new or moved one must name its parent, with or
// without an overlay, and is refused alike.
func defaultIsImpliedBase(all []types.GovernanceUnit, id uuid.UUID, mode string) bool {
	byID := unitsByID(all)
	if _, ok := byID[store.DefaultUnitID]; !ok {
		return false
	}
	parent := byID[id].ParentID
	return mode != types.UnitModePassThrough || (parent != nil && *parent == store.DefaultUnitID)
}

// requestLockedKnobs is the locks a unit write stores: the request's, normalized, when it sends them,
// the stored row's otherwise.
func requestLockedKnobs(req governanceUnitRequest, stored []string) ([]string, error) {
	if req.LockedKnobs == nil {
		return stored, nil
	}
	locks, msg := normalizeLockedKnobs(*req.LockedKnobs)
	if msg != "" {
		return stored, writeRefusal(http.StatusUnprocessableEntity, reasonGovernanceUnitRequestInvalid, "%s", msg)
	}
	return locks, nil
}

// checkLockedGraphWrite is checkGraphWrite, then the locks, which bind every writer, a narrowing
// included (governance_locks.go).
func (s *Server) checkLockedGraphWrite(p types.GovernanceUnit, all []types.GovernanceUnit, b types.Boundary, limit int) (types.GovernanceUnit, *ResolvedUnit, error) {
	p, res, err := s.checkGraphWrite(p, all, limit)
	if err != nil {
		return p, res, err
	}
	return p, res, s.checkUnitLocks(p, res, all, b, limit)
}

// storedUnitMode is the mode of the stored row id, own_walls when there is none.
func storedUnitMode(all []types.GovernanceUnit, id uuid.UUID) string {
	if i := slices.IndexFunc(all, func(x types.GovernanceUnit) bool { return x.ID == id }); i >= 0 && all[i].Mode != "" {
		return all[i].Mode
	}
	return types.UnitModeOwnWalls
}

// checkGraphWrite refuses a row that would break the graph and resolves it: its base must exist, no
// path through it may repeat or be longer than limit, an overlay may name nothing its base does not
// permit, and no descendant may be left with a policy nothing satisfies.
func (s *Server) checkGraphWrite(p types.GovernanceUnit, all []types.GovernanceUnit, limit int) (types.GovernanceUnit, *ResolvedUnit, error) {
	proposed := append(slices.DeleteFunc(slices.Clone(all), func(x types.GovernanceUnit) bool { return x.ID == p.ID }), p)
	byID := unitsByID(proposed)
	if p.ParentID != nil {
		if _, ok := byID[*p.ParentID]; !ok {
			return p, nil, writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "parent_id: no such profile")
		}
	}
	descendants := descendantsOf(proposed, p.ID)
	for _, row := range append([]types.GovernanceUnit{p}, descendants...) {
		if _, err := chainFromRows(byID, row.ID, limit); err != nil {
			switch {
			case errors.Is(err, errUnitCycle):
				return p, nil, writeRefusal(http.StatusConflict, reasonGovernanceUnitCycle,
					"this change would make %q (through its base) its own base", row.Name)
			case errors.Is(err, errUnitDepth):
				return p, nil, writeRefusal(http.StatusConflict, reasonGovernanceUnitDepth,
					"this change would put %q more than %d units deep, the maximum unit depth (governance_max_depth)", row.Name, limit)
			}
			return p, nil, err
		}
	}
	chain, err := chainFromRows(byID, p.ID, limit)
	if err != nil {
		return p, nil, err
	}
	if p.Composed() {
		if ref := s.checkOverlay(p, chain, s.storedCeilingGrants(all, p.ID)); ref != nil {
			return p, nil, ref
		}
	}
	res, err := s.composeChain(chain)
	if err != nil {
		return p, nil, unsatisfiableWrite(err, p.Name)
	}
	for _, d := range descendants {
		dchain, err := chainFromRows(byID, d.ID, limit)
		if err == nil {
			_, err = s.composeChain(dchain)
		}
		if err != nil {
			if u, ok := isOverlayUnsatisfiable(err); ok {
				return p, nil, writeRefusal(http.StatusConflict, reasonGovernanceOverlayUnsatisfiable,
					"this change would leave profile %q with a policy nothing satisfies (%s)", d.Name, u.Detail)
			}
			return p, nil, err
		}
	}
	return p, res, nil
}

// unsatisfiableWrite maps a composition failure of the row being written to its refusal.
func unsatisfiableWrite(err error, name string) error {
	if u, ok := isOverlayUnsatisfiable(err); ok {
		return writeRefusal(http.StatusConflict, reasonGovernanceOverlayUnsatisfiable,
			"profile %q cannot be applied: %s", name, u.Detail)
	}
	return err
}

// checkOverlay is the strict, write-time reading of an overlay against its resolved base: a value
// outside the base, a grant the base does not hold, or an overlay that would make the effective
// policy invalid is the author's to fix. A gated api_key grant is refused only when this write adds or
// changes it: stored is the effective grants of the row being replaced, which, with the base's, are held.
func (s *Server) checkOverlay(p types.GovernanceUnit, chain []types.GovernanceUnit, stored []types.GrantSpec) *unitWriteError {
	base := s.deploymentAuthority()
	var baseAuthored types.ResourceLimits
	if len(chain) > 1 {
		res, err := s.composeChain(chain[1:])
		if err != nil {
			return writeRefusal(http.StatusConflict, reasonGovernanceOverlayUnsatisfiable,
				"the profile this one builds on cannot be applied: %s", adminResolveError(err))
		}
		base, baseAuthored = composer.Authority{Ceiling: res.Ceiling, Limits: res.Limits}, res.AuthoredResources
	}
	if p.Overlay.EligibleGrants != nil {
		for _, g := range *p.Overlay.EligibleGrants {
			if err := governanceGrantWithinCeiling(g, base.Ceiling.EligibleGrants); err != nil {
				return writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "overlay.eligible_grants: %v", err)
			}
		}
		if err := ceilingDuplicatePairing(*p.Overlay.EligibleGrants); err != nil {
			return writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "overlay.eligible_grants: %v", err)
		}
	}
	ov := overlayOf(p)
	// Every refusal of the author's own overlay is a 400, an empty meet included (a method the base
	// excludes): 409 governance_overlay_unsatisfiable is for a BASE change that strands a descendant.
	if err := composer.ValidateUnitOverlay(base, ov); err != nil {
		return writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid, "%v", err)
	}
	// What the overlay adds (an llm_inspection mode, a tool rule, a UI app) gets the validation a
	// ceiling gets, but only when the overlay is what made it fail: a deployment default this
	// validator dislikes is not the author's to fix.
	if eff, _, err := composer.ApplyUnitOverlay(base, ov); err == nil {
		// A maximum where the base authored no size is the size, so the member cap is compared, not
		// the maximum (memberCapOf).
		if raises := memberCapRaises(s.memberCapOf(authoredAfter(baseAuthored, p, eff), eff.Limits, eff.Ceiling.Resources),
			s.memberCapOf(baseAuthored, base.Limits, base.Ceiling.Resources)); len(raises) > 0 {
			return writeRefusal(http.StatusBadRequest, reasonGovernanceOverlayInvalid,
				"overlay_limits: raises the member size above what the profile it builds on allows: %s", strings.Join(raises, ", "))
		}
		if verr := validateAuthoredPolicySpecHolding(eff.Ceiling, append(slices.Clone(base.Ceiling.EligibleGrants), stored...)); verr != nil && validatePolicySpec(base.Ceiling) == nil {
			return writeRefusal(http.StatusBadRequest, specRefusalReason(verr, reasonGovernanceOverlayInvalid), "invalid overlay: %v", verr)
		}
	}
	return nil
}

// descendantsOf is every profile that composes, directly or through other profiles, on id, by name.
// It walks with a visited set, so a seeded cycle ends the walk instead of looping.
func descendantsOf(rows []types.GovernanceUnit, id uuid.UUID) []types.GovernanceUnit {
	byID := unitsByID(rows)
	var out []types.GovernanceUnit
	for _, r := range rows {
		if r.ID == id {
			continue
		}
		seen := map[uuid.UUID]bool{r.ID: true}
		for cur := r.ParentID; cur != nil && !seen[*cur]; cur = byID[*cur].ParentID {
			if *cur == id {
				out = append(out, r)
				break
			}
			seen[*cur] = true
			if _, ok := byID[*cur]; !ok {
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b types.GovernanceUnit) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// handleCreateGovernanceUnit mints a fresh id and writes a new profile
// (201). A name another profile already holds is a caller-fixable 409, never a
// raw driver error. operatorOnly (routes.go).
func (s *Server) handleCreateGovernanceUnit(w http.ResponseWriter, r *http.Request) {
	s.writeGovernanceUnit(w, r, uuid.New(), http.StatusCreated)
}

// handleUpdateGovernanceUnit replaces the profile at {id} (200), rename
// included — renaming has to work, because ON DELETE RESTRICT makes
// delete-and-recreate impossible for a profile that is actually assigned. A PUT
// naming an id no row holds is a 404 unless Config.GovernanceUnitPutCreates.
// operatorOnly (routes.go).
func (s *Server) handleUpdateGovernanceUnit(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "governance profile")
	if !ok || refuseDefaultUnitWrite(w, id) {
		return
	}
	s.writeGovernanceUnit(w, r, id, http.StatusOK)
}

// handleDeleteGovernanceUnit removes a profile (204), or 409 when it is
// still ASSIGNED or still the base of another profile.
//
// The 409 is the whole point of the FK's ON DELETE RESTRICT: cascading
// the assignments away would move every member of this profile back to the
// deployment ceiling — a silent WIDENING, with no audit line saying so and
// nothing for an admin to notice. Refusing makes the widening a deliberate,
// separately-audited act (delete the assignments first). A base with children is refused the same
// way, naming them, because deleting it would widen every child to the deployment. operatorOnly
// (routes.go).
func (s *Server) handleDeleteGovernanceUnit(w http.ResponseWriter, r *http.Request) {
	mode, ok := s.unitWriteMode(w, r)
	if !ok {
		return
	}
	id, ok := parseIDParam(w, r, "id", "governance profile")
	if !ok || refuseDefaultUnitWrite(w, id) {
		return
	}
	under, ok := pruneUnder(w, r)
	if !ok {
		return
	}
	if s.isUnitAdminCaller(r.Context()) {
		s.deleteUnitInScope(w, r, id, under)
		return
	}
	if mode == govQueue {
		// A delete is never exempt: it widens everything its profile bound, and the store refuses
		// an assigned profile only after the fact.
		s.holdUnitDelete(w, r, id, under)
		return
	}
	var data map[string]any
	var err error
	if under != nil {
		var name string
		name, err = s.deleteUnitUnder(r.Context(), id, *under)
		data = map[string]any{"name": name}
	} else if named, ok := s.cfg.Store.(interface {
		DeleteGovernanceUnitNamed(context.Context, uuid.UUID) (string, error)
	}); ok {
		// The name is read in the delete's own transaction, so the audit row names the row removed.
		var name string
		name, err = named.DeleteGovernanceUnitNamed(r.Context(), id)
		data = map[string]any{"name": name}
	} else {
		data, err = s.readDeleteAudit(r.Context(), func(q store.Querier) (map[string]any, error) {
			row, err := store.GetGovernanceUnitQ(r.Context(), q, id, false)
			return map[string]any{"name": row.Name}, err
		})
		if err == nil {
			err = s.cfg.Store.DeleteGovernanceUnit(r.Context(), id)
		}
	}
	if answerNotUnder(w, err) || s.writeUnitDeleteError(w, r, err) {
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"governance.unit.delete", id.String(), "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindUnit, id.String(), "success", nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// defaultUnitReadonlyMsg is the refusal of a write to the Default unit.
const defaultUnitReadonlyMsg = "The Default unit is set by WARDYN_DEFAULT_POLICY; change that and redeploy"

// defaultUnitWriteRefusal is the 409 for a write to id when id is the Default unit, else nil. Its walls
// are the deployment default, read at resolve, so no stored write could change them.
func defaultUnitWriteRefusal(id uuid.UUID) *unitWriteError {
	if id != store.DefaultUnitID {
		return nil
	}
	return writeRefusal(http.StatusConflict, reasonGovernanceUnitDefaultReadonly, "%s", defaultUnitReadonlyMsg)
}

// refuseDefaultUnitWrite writes defaultUnitWriteRefusal and reports true when there is one.
func refuseDefaultUnitWrite(w http.ResponseWriter, id uuid.UUID) bool {
	if e := defaultUnitWriteRefusal(id); e != nil {
		writeErrorReason(w, e.status, e.reason, e.msg)
		return true
	}
	return false
}

// writeUnitDeleteError answers a failed profile delete (or a dry run of one) and reports true, or
// reports false for a nil error.
func (s *Server) writeUnitDeleteError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	if notFoundIf(w, err, "governance profile", reasonGovernanceUnitNotFoundByID) {
		return true
	}
	var children *store.ErrProfileHasChildren
	if errors.As(err, &children) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse, fmt.Sprintf(
			"this governance profile is the base of %s — delete or re-base them first "+
				"(deleting it would silently widen them back to the deployment ceiling)", strings.Join(children.Names, ", ")))
		return true
	}
	var pinned *store.ErrUnitPinned
	if errors.As(err, &pinned) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse, unitPinnedMsg(pinned))
		return true
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse,
			"this governance profile is still assigned — delete its assignments first "+
				"(deleting it while assigned would silently widen everyone it bounds back to the deployment ceiling)")
		return true
	}
	writeServerError(w, r, "delete governance profile", err)
	return true
}

// unitPinnedMsg is the 409 a unit delete gets while workspaces or organisation components name it as
// their owning unit.
func unitPinnedMsg(e *store.ErrUnitPinned) string {
	var parts []string
	if len(e.Workspaces) > 0 {
		parts = append(parts, "workspace(s) "+strings.Join(e.Workspaces, ", "))
	}
	if len(e.Components) > 0 {
		parts = append(parts, "component(s) "+strings.Join(e.Components, ", "))
	}
	names := "a workspace or component"
	if len(parts) > 0 {
		names = strings.Join(parts, " and ")
	}
	return "this governance profile is pinned by " + names + "; unpin them first"
}
