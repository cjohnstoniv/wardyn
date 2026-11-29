// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ── Governance (migration 0052) ─────────────────────────────────────────────

// GovernanceUnitRequest is the POST /governance/units / PUT
// /governance/units/{id} body — one named ceiling. ID/CreatedAt/UpdatedAt/
// CreatedBy are never accepted from the wire, matching DriveRequest: the id
// comes from the path (an update) or the server (a create), and provenance is
// always server-assigned.
type GovernanceUnitRequest struct {
	Name    string           `json:"name"`
	Ceiling RunPolicySpec    `json:"ceiling"`
	Limits  GovernanceLimits `json:"limits"`
	// Contact is who owns the profile and how a person it refuses asks for a
	// change. nil leaves the stored contact unchanged (an older caller that
	// never sets it cannot wipe it); a pointer to an empty Contact clears it.
	Contact *PolicyContact `json:"contact,omitempty"`
	// ParentID, Overlay and OverlayLimits are a composed profile's members. Left nil they are
	// omitted, which keeps the stored value; ApplyGovernance sets each to an explicit JSON null when
	// it must clear one, so a repeat apply reproduces the document and not a merge of it.
	ParentID      json.RawMessage `json:"parent_id,omitempty"`
	Overlay       json.RawMessage `json:"overlay,omitempty"`
	OverlayLimits json.RawMessage `json:"overlay_limits,omitempty"`
	// Mode is own_walls or pass_through; "" keeps the stored mode (own_walls on a create).
	Mode string `json:"mode,omitempty"`
	// LockedKnobs replaces the knobs the unit locks for the units below it; nil keeps the stored
	// locks. ApplyGovernance sends an empty list when it must clear them.
	LockedKnobs *[]string `json:"locked_knobs,omitempty"`
	// DomainReasons replaces the unit's allowlist reasons; nil keeps the stored ones. ApplyGovernance sends {} to clear.
	DomainReasons *map[string]string `json:"domain_reasons,omitempty"`
}

// withComposition sets the request's composition members from p. Nothing is sent when neither p nor
// the stored profile it replaces is composed, so a standalone apply is byte-identical to before.
func (r *GovernanceUnitRequest) withComposition(p GovernanceUnit, replacing *GovernanceUnit) {
	if !p.Composed() && (replacing == nil || !replacing.Composed()) {
		return
	}
	r.ParentID, r.Overlay, r.OverlayLimits = jsonOrNull(p.ParentID), jsonOrNull(p.Overlay), jsonOrNull(p.OverlayLimits)
}

// jsonOrNull marshals a pointer member, or the explicit null for a nil one.
func jsonOrNull[T any](v *T) json.RawMessage {
	if v == nil {
		return json.RawMessage("null")
	}
	b, _ := json.Marshal(v) // plain data structs: cannot fail
	return b
}

// GovernanceUnitResponse is a profile write's body: the saved profile plus
// any omission warnings the write raised (a ceiling grant the deployment no
// longer provisions — see internal/api/governance.go's reintersect note).
type GovernanceUnitResponse struct {
	Unit     GovernanceUnit `json:"unit"`
	Warnings []string       `json:"warnings,omitempty"`
}

// GovernanceMembershipRequest is POST /governance/memberships's body. There is
// no PUT for a membership: the natural key (unit_id, subject_type, subject) upserts,
// so a subject holds one membership per unit and re-posting one updates its
// priority and home. Home marks the unit a person runs in when a run names none.
type GovernanceMembershipRequest struct {
	SubjectType CapabilitySubjectType `json:"subject_type"`
	Subject     string                `json:"subject"`
	UnitID      uuid.UUID             `json:"unit_id"`
	Priority    int                   `json:"priority"`
	Home        bool                  `json:"home,omitempty"`
}

// GovernanceDocument is GET /governance's body and ApplyGovernance's
// parameter: every profile plus every assignment. `wardyn governance get`
// prints this verbatim; ApplyGovernance strict-decodes it back.
type GovernanceDocument struct {
	Units       []GovernanceUnit       `json:"units"`
	Memberships []GovernanceMembership `json:"memberships"`
	// Restrictions are the deny-only lists that follow people, upserted by name.
	Restrictions []Restriction `json:"restrictions,omitempty"`
	// MaxDepth is the server's maximum unit depth, as GET /governance reports it. An apply never
	// sends it: the limit is site_config.governance_max_depth.
	MaxDepth int `json:"max_depth,omitempty"`
	// Admins is each unit's unit admins, by unit name (GET /governance's unit_admins). An apply
	// grants the ones the server lacks; --prune also revokes the ones the document omits.
	Admins map[string][]GovernanceAdminSubject `json:"admins,omitempty"`
	// Deciders is each unit's own hold-deciding rules, by unit name (GET /governance's deciders, own rules
	// only; inherited rules are the unit above's). Absent (nil): not planned and never pruned. Present, even
	// empty: an apply puts each listed unit's rules; --prune also clears the rules of every unit it omits.
	// omitzero keeps an empty section in the encoded document, so it reads back as present.
	Deciders map[string][]DeciderRule `json:"deciders,omitzero"`
	// grants is the server's grants as GetGovernance read them, with their ids, for a plan or an
	// apply against that state. Never encoded.
	grants []GovernanceUnitAdmin
}

// GovernanceChangeDiff is a pending change's server-rendered diff: the target's
// current and proposed rows (both redacted for read) and the changed field
// paths. The client never computes its own.
type GovernanceChangeDiff struct {
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
	Changed []string        `json:"changed,omitempty"`
	// Review is what the server read of the change when it was proposed; nil reads as not checked.
	Review *GovernanceChangeReview `json:"review,omitempty"`
}

// GovernanceChange is one governance write held for a second approver: the
// body of a 202's pending_change, and the row the /governance/changes routes
// list, approve and reject. State is pending, applied, rejected, expired or
// stale.
type GovernanceChange struct {
	ID         uuid.UUID            `json:"id"`
	TargetKind string               `json:"target_kind"`
	Op         string               `json:"op"`
	TargetKey  string               `json:"target_key"`
	State      string               `json:"state"`
	ProposedBy string               `json:"proposed_by"`
	ProposedAt time.Time            `json:"proposed_at"`
	ExpiresAt  time.Time            `json:"expires_at"`
	Diff       GovernanceChangeDiff `json:"diff"`
	DecidedBy  string               `json:"decided_by,omitempty"`
	DecidedAt  *time.Time           `json:"decided_at,omitempty"`
	// DraftedWithSession is the assistant session the change was drafted in, set only when the server verified
	// it. It is informational: it changes no verdict, risk or approval count.
	DraftedWithSession *uuid.UUID `json:"drafted_with_session,omitempty"`
	// Reason is a rejection's optional explanation.
	Reason string `json:"reason,omitempty"`
	// Note is the proposer's reason and ticket for the change; absent when none was written.
	Note *GovernanceChangeNote `json:"note,omitempty"`
	// Approvers is who could decide the change, the proposer left out (GET
	// /governance/changes/{id} only).
	Approvers []GovernanceChangeApprover `json:"approvers,omitempty"`
	// Approvals is where the change stands when more than one approval is required; nil means one person
	// decides.
	Approvals *GovernanceChangeApprovals `json:"approvals,omitempty"`
	// TokensRevocationFailed is set on an approval's answer only: the change is applied, but it could
	// not revoke every API token that may still hold the role it took away. Detail is the server's remedy.
	TokensRevocationFailed bool `json:"tokens_revocation_failed,omitempty"`
	// RunsEndFailed is set on an approval's answer only: a service identity suspension is applied, but
	// it could not end every live run of the identity. Detail is the server's remedy.
	RunsEndFailed bool   `json:"runs_end_failed,omitempty"`
	Detail        string `json:"detail,omitempty"`
	// Warnings is set on a 202's pending_change only: advisory sentences for the proposer, such as a deciders
	// rule under which a host rule hold is decided once at most. They are not stored with the change.
	Warnings []string `json:"warnings,omitempty"`
}

// GovernanceChangeNote is what the proposer wrote on a held change: why it is wanted, and an optional
// ticket reference. Free text, shown as text.
type GovernanceChangeNote struct {
	Reason string `json:"reason,omitempty"`
	Ticket string `json:"ticket,omitempty"`
}

// GovernanceDeferredWrite is a write ApplyGovernanceResult did not send because
// the profile it names (an assignment's profile, or a child profile's base) has
// a write pending approval. Apply again once
// that change is approved.
type GovernanceDeferredWrite struct {
	SubjectType CapabilitySubjectType `json:"subject_type"`
	Subject     string                `json:"subject"`
	// Profile is the pending profile's name.
	Unit string `json:"unit"`
	// Base is set when the deferred write is a PROFILE rather than an assignment: Profile is the
	// child that was not sent, Base the profile it composes on whose write is pending.
	Base string `json:"base,omitempty"`
	// Kind is "deciders" for a unit's rules write; "" for a profile or an assignment.
	Kind string `json:"kind,omitempty"`
}

// PendingApprovalError is returned when a write was held for a second approver
// instead of applied (the server answered 202 with a pending_change). It is not
// a failure of the request: nothing is applied until the change is approved
// (ApproveGovernanceChange, or `wardyn governance changes approve`).
type PendingApprovalError struct {
	// Changes are the writes held for approval.
	Changes []GovernanceChange
	// Deferred are the apply's writes that depend on a pending one and were
	// not sent (ApplyGovernance only).
	Deferred []GovernanceDeferredWrite
	// PruneSkipped is true when prune was requested and did not run to
	// completion because a write was pending (ApplyGovernance only).
	PruneSkipped bool
}

func (e *PendingApprovalError) Error() string {
	ids := make([]string, len(e.Changes))
	for i, ch := range e.Changes {
		ids[i] = ch.ID.String()
	}
	msg := fmt.Sprintf("pending approval: %d governance change(s) stored, not applied (%s)",
		len(e.Changes), strings.Join(ids, ", "))
	if n := len(e.Deferred); n > 0 {
		msg += fmt.Sprintf("; %d dependent write(s) deferred", n)
	}
	if e.PruneSkipped {
		msg += "; prune skipped"
	}
	return msg
}

// GetGovernance returns every governance profile and assignment. GET
// /api/v1/governance.
func (c *Client) GetGovernance(ctx context.Context) (GovernanceDocument, error) {
	var read governanceRead
	if err := c.do(ctx, http.MethodGet, "/api/v1/governance", nil, &read); err != nil {
		return GovernanceDocument{}, err
	}
	out := read.GovernanceDocument
	out.Admins = adminsByUnitName(out.Units, read.UnitAdmins)
	out.Deciders = decidersByUnitName(out.Units, read.Deciders)
	if len(read.UnitAdmins) > 0 {
		out.grants = read.UnitAdmins
	}
	return out, nil
}

// governanceMembershipKey is the natural key ApplyGovernance and
// handleUpsertGovernanceMembership both upsert a membership by: the unit (by name, as a document
// moves between servers) and the subject. The subject is folded the way
// validateGovernanceMembership stores it, so a document's "Alice@Corp.com" meets the stored
// "alice@corp.com" instead of reading as one delete plus one create.
func governanceMembershipKey(unit string, subjectType CapabilitySubjectType, subject string) string {
	switch subjectType {
	case types.CapabilitySubjectAll:
		subject = ""
	case types.CapabilitySubjectGroup:
		// A subject the server would refuse stays as written; the write reports it.
		if canon, ok := types.CanonicalGroupSubject(subject); ok {
			subject = canon
		}
	case types.CapabilitySubjectUser:
		subject = types.CanonicalUserSubject(subject)
	default:
		subject = strings.TrimSpace(subject)
	}
	return unit + "\x00" + string(subjectType) + "\x00" + subject
}

// membershipUnitName is the name a membership's unit id has in the document (fileIDToName), else on
// the server (currentIDToName), else the id itself.
func membershipUnitName(id uuid.UUID, fileIDToName, currentIDToName map[uuid.UUID]string) string {
	if name, ok := fileIDToName[id]; ok {
		return name
	}
	if name, ok := currentIDToName[id]; ok {
		return name
	}
	return id.String()
}

// defaultUnitOf is the Default unit in units (kind default), nil when there is none.
func defaultUnitOf(units []GovernanceUnit) *GovernanceUnit {
	for i := range units {
		if units[i].Kind == types.UnitKindDefault {
			return &units[i]
		}
	}
	return nil
}

// normalizeComposedParent points a composed document unit with no base at the Default unit, as the
// server stores it, so an older document compares equal to what it wrote.
func normalizeComposedParent(p *GovernanceUnit, def *GovernanceUnit) {
	if def != nil && p.Composed() && p.ParentID == nil {
		id := def.ID
		p.ParentID = &id
	}
}

// governanceUnitChangedFields returns the JSON names of the fields that
// writing p over existing would change, in a fixed order. Empty means the
// write changes nothing observable.
func governanceUnitChangedFields(existing, p GovernanceUnit) []string {
	var fields []string
	if !reflect.DeepEqual(existing.Ceiling, p.Ceiling) {
		fields = append(fields, "ceiling")
	}
	if !reflect.DeepEqual(existing.Limits, p.Limits) {
		fields = append(fields, "limits")
	}
	if p.Contact != nil && !reflect.DeepEqual(existing.Contact, p.Contact) {
		fields = append(fields, "contact")
	}
	if !reflect.DeepEqual(existing.ParentID, p.ParentID) {
		fields = append(fields, "parent_id")
	}
	if !reflect.DeepEqual(existing.Overlay, p.Overlay) {
		fields = append(fields, "overlay")
	}
	if !reflect.DeepEqual(existing.OverlayLimits, p.OverlayLimits) {
		fields = append(fields, "overlay_limits")
	}
	// An absent mode keeps the stored one, as the write does.
	if p.Mode != "" && p.Mode != cmpOr(existing.Mode, types.UnitModeOwnWalls) {
		fields = append(fields, "mode")
	}
	if !slices.Equal(sortedKnobs(existing.LockedKnobs), sortedKnobs(p.LockedKnobs)) {
		fields = append(fields, "locked_knobs")
	}
	if domainReasonsDiffer(existing.DomainReasons, p.DomainReasons) {
		fields = append(fields, "domain_reasons")
	}
	return fields
}

// sortedKnobs is a locked_knobs list in the server's order (sorted, without repeats).
func sortedKnobs(knobs []string) []string {
	out := slices.Clone(knobs)
	slices.Sort(out)
	return slices.Compact(out)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// governanceUnitUnchanged reports whether writing p over existing would
// change nothing observable — the check ApplyGovernance runs before every
// profile write so a `get | apply` round trip on an unchanged install issues
// ZERO writes and records ZERO audit rows, rather than re-asserting every
// profile's content on every apply (#1108's stated no-op contract; stricter
// than ApplyDrives, which always re-PUTs/re-POSTs).
func governanceUnitUnchanged(existing, p GovernanceUnit) bool {
	return len(governanceUnitChangedFields(existing, p)) == 0
}

// governanceUnitStep is the step a profile write makes: an update of the
// stored profile replacing, or a create when there is none.
func governanceUnitStep(name string, replacing *GovernanceUnit) ApplyStep {
	if replacing == nil {
		return ApplyStep{Kind: "unit", Op: "create", Name: name}
	}
	return ApplyStep{Kind: "unit", Op: "update", Name: name, ID: &replacing.ID}
}

// governanceMembershipStep is the step an assignment upsert makes. name is the
// profile's name, or "" when the apply does not know it; the id stands in then.
func governanceMembershipStep(a GovernanceMembership, name string) ApplyStep {
	profile := name
	if profile == "" {
		profile = a.UnitID.String()
	}
	return ApplyStep{Kind: "membership", Op: "upsert", SubjectType: a.SubjectType, Subject: a.Subject, Unit: profile}
}

// governanceMembershipErr names the assignment a failed upsert was writing; nil
// stays nil.
func governanceMembershipErr(a GovernanceMembership, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("apply governance assignment (%s %q): %w", a.SubjectType, a.Subject, err)
}

// governanceWriteOrder returns the indexes of profiles with every base before the profiles composed
// on it, otherwise in document order. A base is matched by the id the document's own entry carries
// (fileIDToName); a base outside the document is already on the target and adds no edge. Two entries
// with one name (as the server trims it) or one nonzero id are refused: either would be matched to
// whichever entry came last.
func governanceWriteOrder(profiles []GovernanceUnit, fileIDToName map[uuid.UUID]string) ([]int, error) {
	indexByName := make(map[string]int, len(profiles))
	trimmed := make(map[string]bool, len(profiles))
	byID := make(map[uuid.UUID]string, len(profiles))
	for i, p := range profiles {
		name := strings.TrimSpace(p.Name)
		if trimmed[name] {
			return nil, fmt.Errorf("the document has more than one governance profile named %q", name)
		}
		trimmed[name] = true
		if other, dup := byID[p.ID]; dup && p.ID != uuid.Nil {
			return nil, fmt.Errorf("governance profiles %q and %q have the same id %s", other, p.Name, p.ID)
		}
		byID[p.ID] = p.Name
		indexByName[p.Name] = i
	}
	order := make([]int, 0, len(profiles))
	state := make([]byte, len(profiles)) // 0 new, 1 in progress, 2 emitted
	var visit func(i int) error
	visit = func(i int) error {
		switch state[i] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("governance profile %q is part of a parent_id cycle", profiles[i].Name)
		}
		state[i] = 1
		if b := profiles[i].ParentID; b != nil {
			if j, ok := indexByName[fileIDToName[*b]]; ok {
				if err := visit(j); err != nil {
					return err
				}
			}
		}
		state[i] = 2
		order = append(order, i)
		return nil
	}
	for i := range profiles {
		if err := visit(i); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// governancePruneOrder returns profiles with every profile before the base it composes on, so a
// delete never meets the 409 a still-referenced base gives. Depth in the stored graph decides it.
func governancePruneOrder(profiles []GovernanceUnit) []GovernanceUnit {
	byID := make(map[uuid.UUID]GovernanceUnit, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	depth := func(p GovernanceUnit) int {
		d := 0
		for ; p.ParentID != nil && d <= len(profiles); d++ { // bounded: the server refuses cycles, a bad document must not hang
			next, ok := byID[*p.ParentID]
			if !ok {
				break
			}
			p = next
		}
		return d
	}
	out := append([]GovernanceUnit(nil), profiles...)
	sort.SliceStable(out, func(i, j int) bool { return depth(out[i]) > depth(out[j]) })
	return out
}

// ApplyGovernance upserts every profile and assignment doc names, over the
// existing POST /governance/units, PUT /governance/units/{id} and POST
// /governance/memberships routes — there is no bulk-write route, and none is
// added.
//
// A PROFILE is routed BY NAME, not by id — the divergence from ApplyDrives,
// and the reason is Name's role server-side: it is the UNIQUE human handle an
// admin actually authors and assigns by (governance.go's own words), while a
// drive's id is what GetDrives/ApplyDrives round-trip on. Upserting by id
// would make a hand-maintained, version-controlled governance.json (written
// once, with no ids, and re-applied against the same install repeatedly) fail
// its second apply with a 409 name conflict — the exact "config lives in git
// next to the rest of the install" workflow #1108 exists for. So ApplyGovernance
// reads the CURRENT state first, and: a doc profile whose Name matches an
// existing one is PUT to that existing row's real id (rename is therefore not
// expressible through apply — Name IS the identity a file's entries are
// matched against); a Name with no existing match is POSTed fresh. Either way,
// a profile whose Ceiling and Limits are BYTE-IDENTICAL to what is already
// stored is skipped entirely (governanceUnitUnchanged) — the no-op
// contract's other half, since the server audits every profile write
// unconditionally.
//
// An ASSIGNMENT carries no id on write (server-assigned, same as
// DriveGrantRequest), and is upserted purely by its own natural key
// (subject_type, subject) — skipped, the same way, when the existing row
// already names the same profile at the same priority. Its ProfileID is
// resolved against the SAME apply's own profile list before being sent: an id
// in doc.Assignments naming one of doc.Profiles's ORIGINAL (pre-write) ids is
// translated to that profile's real post-write id, so a document produced by
// GetGovernance against a POPULATED install reproduces both profiles and
// assignments when applied to an EMPTY one, even though the empty install
// mints entirely new profile ids. An assignment whose ProfileID names no
// profile in this same doc is sent exactly as given, trusting it as an
// already-real id on the target (the case for an assignments-only file, or one
// applied twice against the SAME install).
//
// prune, when true, additionally DELETES every server-side profile or
// assignment doc does not name (assignments first, since a profile still
// referenced by a to-be-pruned assignment fails the FK restrict). Without it —
// the default — nothing present server-side but absent from doc is touched,
// matching drive set's own "nothing the file omits is touched" rule.
//
// doc itself is never modified, so the same document can be applied again,
// after a success or after a partial failure (ApplyGovernanceResult's Steps
// say which writes landed). On success, the returned document is a fresh
// GetGovernance — the authoritative post-write state.
//
// When the deployment requires a second approver for governance writes, a
// write is held as a pending change instead of applied. ApplyGovernance then
// returns the fresh document and a *PendingApprovalError (check with
// errors.As) rather than reporting success: an assignment naming a profile
// whose write is pending is not sent, and prune does not run. Use
// ApplyGovernanceResult to read the pending and deferred lists as data.
func (c *Client) ApplyGovernance(ctx context.Context, doc GovernanceDocument, prune bool) (GovernanceDocument, error) {
	res, err := c.ApplyGovernanceResult(ctx, doc, prune)
	if err != nil {
		// The writes held before the failure are still held: errors.As still finds their change ids.
		if len(res.Pending) > 0 {
			err = errors.Join(err, &PendingApprovalError{Changes: res.Pending, Deferred: res.Deferred, PruneSkipped: res.PruneSkipped})
		}
		return GovernanceDocument{}, err
	}
	if len(res.Pending) > 0 {
		return res.Document, &PendingApprovalError{
			Changes: res.Pending, Deferred: res.Deferred, PruneSkipped: res.PruneSkipped,
		}
	}
	return res.Document, nil
}

// GovernanceApplyResult is ApplyGovernanceResult's answer.
type GovernanceApplyResult struct {
	// Document is a fresh GetGovernance after the apply: what is actually in
	// force, which excludes every pending write.
	Document GovernanceDocument `json:"document"`
	// Pending are the writes held for a second approver. Nothing in them is
	// applied until they are approved.
	Pending []GovernanceChange `json:"pending,omitempty"`
	// Deferred are the assignments not sent because the profile they name has
	// a pending write. Apply again once that change is approved.
	Deferred []GovernanceDeferredWrite `json:"deferred,omitempty"`
	// PruneSkipped is true when prune was requested and did not run to
	// completion because a write was pending.
	PruneSkipped bool `json:"prune_skipped,omitempty"`
	// Steps are the writes issued, in order, with their outcome. Unchanged
	// items are omitted.
	Steps []ApplyStep `json:"steps,omitempty"`
}

// writeChangedUnit sends one unit write the server does not already hold and records its step. It answers the
// saved unit, or nil when the server holds the write for approval (recorded in Pending; the unit is marked pending).
func (c *Client) writeChangedUnit(ctx context.Context, p, existing GovernanceUnit, exists bool, res *GovernanceApplyResult, pendingProfile map[string]bool) (*GovernanceUnit, error) {
	var replacing *GovernanceUnit
	if exists {
		replacing = &existing
	}
	step := governanceUnitStep(p.Name, replacing)
	got, warnings, pending, werr := c.writeGovernanceUnit(ctx, p, replacing)
	step = step.withOutcome(pending != nil, werr)
	step.Warnings = warnings
	res.Steps = append(res.Steps, step)
	if werr != nil {
		return nil, werr
	}
	if pending != nil {
		res.Pending = append(res.Pending, *pending)
		pendingProfile[p.Name] = true
		return nil, nil
	}
	return &got, nil
}

// ApplyGovernanceResult is ApplyGovernance with the pending-approval outcome
// returned as data, not an error: a 202 pending change is an expected result
// under four-eyes, not a failure. See ApplyGovernance for the matching and
// ordering rules.
//
// A profile or assignment write the server holds for approval is recorded in
// Pending. An assignment naming a profile with a pending write is recorded in
// Deferred and never sent (its profile id is not final). Prune runs only when
// no write in the apply is pending, and stops at the first pending delete;
// PruneSkipped says so.
func (c *Client) ApplyGovernanceResult(ctx context.Context, doc GovernanceDocument, prune bool) (GovernanceApplyResult, error) {
	doc = withoutExpiring(doc) // elevations are granted through requests, never written or pruned here
	current, err := c.GetGovernance(ctx)
	if err != nil {
		return GovernanceApplyResult{}, fmt.Errorf("read current governance state: %w", err)
	}
	current = withoutExpiring(current)
	return c.applyGovernanceTo(ctx, current, doc, prune, nil, "")
}

// applyGovernanceTo is ApplyGovernanceResult's apply over current as read (narrowed, for the Under variant).
// beforePrune, when set, runs once just before the first prune write; its error stops the apply there.
// underQuery goes on each prune write (pruneAll).
func (c *Client) applyGovernanceTo(ctx context.Context, current, doc GovernanceDocument, prune bool, beforePrune func(context.Context) error,
	underQuery string) (res GovernanceApplyResult, err error) {
	// The writes below record each saved row in doc's slices; copy them first, so the caller's document is
	// never changed and applying it again still finds the ids its own entries carry.
	doc.Units, doc.Memberships, doc.Restrictions = slices.Clone(doc.Units), slices.Clone(doc.Memberships), slices.Clone(doc.Restrictions)
	deciders, err := newDeciderPlan(current, doc, prune) // refuses an unknown unit or an invalid rule before any write
	if err != nil {
		return res, err
	}
	profileByName := make(map[string]GovernanceUnit, len(current.Units))
	currentIDToName := make(map[uuid.UUID]string, len(current.Units))
	for _, p := range current.Units {
		profileByName[p.Name] = p
		currentIDToName[p.ID] = p.Name
	}
	assignmentByKey := make(map[string]GovernanceMembership, len(current.Memberships))
	for _, a := range current.Memberships {
		assignmentByKey[governanceMembershipKey(membershipUnitName(a.UnitID, nil, currentIDToName), a.SubjectType, a.Subject)] = a
	}
	def := defaultUnitOf(current.Units)

	// fileIDToName/nameToRealID translate an assignment's ProfileID from
	// "whatever id this SAME file's profile entry carried" to "the id that
	// profile actually holds on THIS server" — see the doc comment above.
	fileIDToName := make(map[uuid.UUID]string, len(doc.Units))
	nameToRealID := make(map[string]uuid.UUID, len(doc.Units))
	// pendingProfile holds the names of profiles whose write was held for
	// approval: an assignment naming one is deferred, never sent.
	pendingProfile := make(map[string]bool)

	for _, p := range doc.Units {
		if p.ID != uuid.Nil {
			fileIDToName[p.ID] = p.Name
		}
	}
	order, err := governanceWriteOrder(doc.Units, fileIDToName)
	if err != nil {
		return GovernanceApplyResult{}, err
	}

	for _, i := range order {
		p := doc.Units[i]
		if p.Kind == types.UnitKindDefault {
			// The Default unit is the server's own: never written, its id the server's.
			if def != nil {
				doc.Units[i] = *def
				nameToRealID[p.Name] = def.ID
			}
			continue
		}
		normalizeComposedParent(&p, def)
		saved := p
		// Every graph reference is rewritten to the id the base holds on THIS server; bases were
		// written first, so nameToRealID has it. A base the document does not carry is sent as given.
		if p.ParentID != nil {
			if baseName, ok := fileIDToName[*p.ParentID]; ok {
				if pendingProfile[baseName] {
					res.Deferred = append(res.Deferred, GovernanceDeferredWrite{Unit: p.Name, Base: baseName})
					pendingProfile[p.Name] = true
					continue
				}
				real := nameToRealID[baseName]
				p.ParentID = &real
			}
		}
		existing, ok := profileByName[p.Name]
		if ok && governanceUnitUnchanged(existing, p) {
			saved = existing
		} else {
			got, werr := c.writeChangedUnit(ctx, p, existing, ok, &res, pendingProfile)
			if werr != nil {
				return res, werr
			}
			if got != nil {
				saved = *got
			}
		}
		doc.Units[i] = saved
		nameToRealID[p.Name] = saved.ID
	}

	plan := membershipPlan{
		fileIDToName: fileIDToName, currentIDToName: currentIDToName, nameToRealID: nameToRealID,
		pendingProfile: pendingProfile, byKey: assignmentByKey,
	}
	for i, a := range doc.Memberships {
		saved, store, err := c.applyMembership(ctx, plan, a, &res)
		if err != nil {
			return res, err
		}
		if store {
			doc.Memberships[i] = saved
		}
	}

	admins := newAdminPlan(current, func(name string) (uuid.UUID, bool) {
		if id, ok := nameToRealID[name]; ok {
			return id, true
		}
		p, ok := profileByName[name]
		return p.ID, ok
	}, pendingProfile)
	if err := c.applyUnitSections(ctx, admins, doc.Admins, deciders, pendingProfile, &res); err != nil {
		return res, err
	}

	if err := c.applyRestrictions(ctx, current, &doc, &res); err != nil {
		return res, err
	}

	if prune {
		if err := c.pruneAll(ctx, current, doc, admins, deciders, beforePrune, underQuery, &res); err != nil {
			return res, err
		}
	}

	res.Document, err = c.GetGovernance(ctx)
	return res, err
}

// membershipPlan is what applyMembership reads: the unit names and ids the document and the server
// carry, the units whose write was held, and the memberships the server already has.
type membershipPlan struct {
	fileIDToName, currentIDToName map[uuid.UUID]string
	nameToRealID                  map[string]uuid.UUID
	pendingProfile                map[string]bool
	byKey                         map[string]GovernanceMembership
}

// applyMembership sends one membership of an apply. store is true when the document entry becomes
// the returned membership: the server's own when it is unchanged, or the one just saved. A deferred
// or held membership is recorded in res and stores nothing.
func (c *Client) applyMembership(ctx context.Context, plan membershipPlan, a GovernanceMembership, res *GovernanceApplyResult) (saved GovernanceMembership, store bool, err error) {
	name, named := plan.fileIDToName[a.UnitID]
	if !named {
		name, named = plan.currentIDToName[a.UnitID]
	}
	if named && plan.pendingProfile[name] {
		res.Deferred = append(res.Deferred, GovernanceDeferredWrite{
			SubjectType: a.SubjectType, Subject: a.Subject, Unit: name,
		})
		return saved, false, nil
	}
	if name, ok := plan.fileIDToName[a.UnitID]; ok {
		if real, ok := plan.nameToRealID[name]; ok {
			a.UnitID = real
		}
	}
	key := governanceMembershipKey(membershipUnitName(a.UnitID, nil, plan.currentIDToName), a.SubjectType, a.Subject)
	if named {
		key = governanceMembershipKey(name, a.SubjectType, a.Subject)
	}
	if existing, ok := plan.byKey[key]; ok && existing.Priority == a.Priority && existing.Home == a.Home {
		return existing, true, nil
	}
	req := GovernanceMembershipRequest{
		SubjectType: a.SubjectType, Subject: a.Subject,
		UnitID: a.UnitID, Priority: a.Priority, Home: a.Home,
	}
	pending, err := c.doPending(ctx, http.MethodPost, "/api/v1/governance/memberships", req, &saved)
	err = governanceMembershipErr(a, err)
	step := governanceMembershipStep(a, name)
	res.Steps = append(res.Steps, step.withOutcome(pending != nil, err))
	if err != nil {
		return saved, false, err
	}
	if pending != nil {
		res.Pending = append(res.Pending, *pending)
		return saved, false, nil
	}
	return saved, true, nil
}

// writeGovernanceUnit creates p, or replaces the stored profile it names, with the warnings the
// server raised on it. A write the server holds for approval comes back as the pending change and a
// zero profile.
func (c *Client) writeGovernanceUnit(ctx context.Context, p GovernanceUnit, replacing *GovernanceUnit) (GovernanceUnit, []string, *GovernanceChange, error) {
	req := GovernanceUnitRequest{Name: p.Name, Ceiling: p.Ceiling, Limits: p.Limits, Contact: p.Contact, Mode: p.Mode}
	req.withComposition(p, replacing)
	req.withDomainReasons(p, replacing)
	// The document's locks replace the stored ones; none sent keeps them, so an empty list clears.
	if len(p.LockedKnobs) > 0 || (replacing != nil && len(replacing.LockedKnobs) > 0) {
		knobs := append([]string{}, p.LockedKnobs...)
		req.LockedKnobs = &knobs
	}
	method, path := http.MethodPost, "/api/v1/governance/units"
	if replacing != nil {
		method, path = http.MethodPut, path+"/"+replacing.ID.String()
	}
	var resp GovernanceUnitResponse
	pending, err := c.doPending(ctx, method, path, req, &resp)
	if err != nil {
		return GovernanceUnit{}, nil, nil, fmt.Errorf("apply governance profile %q: %w", p.Name, err)
	}
	return resp.Unit, resp.Warnings, pending, nil
}

// pruneGovernance deletes every assignment, then every profile, in current that
// doc does not name, each with underQuery (pruneAll). It stops at the first delete
// the server holds for approval (recording it in res.Pending) and reports that as
// skipped=true, because the deletes after it would run against a state that is not final.
func (c *Client) pruneGovernance(ctx context.Context, current, doc GovernanceDocument, underQuery string, res *GovernanceApplyResult) (skipped bool, err error) {
	currentIDToName := make(map[uuid.UUID]string, len(current.Units))
	for _, p := range current.Units {
		currentIDToName[p.ID] = p.Name
	}
	docIDToName := make(map[uuid.UUID]string, len(doc.Units))
	for _, p := range doc.Units {
		docIDToName[p.ID] = p.Name
	}
	keepAssignment := make(map[string]bool, len(doc.Memberships))
	for _, a := range doc.Memberships {
		keepAssignment[governanceMembershipKey(membershipUnitName(a.UnitID, docIDToName, currentIDToName), a.SubjectType, a.Subject)] = true
	}
	// Assignments before profiles: a profile doc drops still fails the FK
	// restrict while a stale assignment of it survives.
	for _, a := range current.Memberships {
		if keepAssignment[governanceMembershipKey(membershipUnitName(a.UnitID, nil, currentIDToName), a.SubjectType, a.Subject)] {
			continue
		}
		pending, err := c.doPending(ctx, http.MethodDelete, "/api/v1/governance/memberships/"+a.ID.String()+underQuery, nil, nil)
		if err != nil {
			err = fmt.Errorf("prune governance assignment (%s %q): %w", a.SubjectType, a.Subject, err)
		}
		id := a.ID
		step := ApplyStep{Kind: "membership", Op: "delete", SubjectType: a.SubjectType, Subject: a.Subject, ID: &id}
		res.Steps = append(res.Steps, step.withOutcome(pending != nil, err))
		if err != nil {
			return false, err
		}
		if pending != nil {
			res.Pending = append(res.Pending, *pending)
			return true, nil
		}
	}
	keepProfile := make(map[string]bool, len(doc.Units))
	for _, p := range doc.Units {
		keepProfile[p.Name] = true
	}
	for _, p := range governancePruneOrder(current.Units) {
		if keepProfile[p.Name] || p.Kind == types.UnitKindDefault {
			continue
		}
		pending, err := c.doPending(ctx, http.MethodDelete, "/api/v1/governance/units/"+p.ID.String()+underQuery, nil, nil)
		if err != nil {
			err = fmt.Errorf("prune governance profile %q: %w", p.Name, err)
		}
		id := p.ID
		step := ApplyStep{Kind: "unit", Op: "delete", Name: p.Name, ID: &id}
		res.Steps = append(res.Steps, step.withOutcome(pending != nil, err))
		if err != nil {
			return false, err
		}
		if pending != nil {
			res.Pending = append(res.Pending, *pending)
			return true, nil
		}
	}
	return false, nil
}

// ListGovernanceChanges lists governance changes held for, or decided by, a
// second approver. state narrows the list (pending, applied, rejected, expired
// or stale); "" leaves it to the server's default. GET
// /api/v1/governance/changes.
func (c *Client) ListGovernanceChanges(ctx context.Context, state string) ([]GovernanceChange, error) {
	path := "/api/v1/governance/changes"
	if state != "" {
		path += "?state=" + url.QueryEscape(state)
	}
	var out []GovernanceChange
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// GetGovernanceChange returns one governance change with its diff. GET
// /api/v1/governance/changes/{id}.
func (c *Client) GetGovernanceChange(ctx context.Context, id uuid.UUID) (GovernanceChange, error) {
	var out GovernanceChange
	err := c.do(ctx, http.MethodGet, "/api/v1/governance/changes/"+id.String(), nil, &out)
	return out, err
}

// ApproveGovernanceChange approves a pending change, which applies it. The
// caller must be a different human from the proposer; the server answers 409
// when the change is no longer pending or has gone stale. POST
// /api/v1/governance/changes/{id}/approve.
func (c *Client) ApproveGovernanceChange(ctx context.Context, id uuid.UUID) (GovernanceChange, error) {
	var out GovernanceChange
	err := c.do(ctx, http.MethodPost, "/api/v1/governance/changes/"+id.String()+"/approve", nil, &out)
	return out, err
}

// RejectGovernanceChange rejects a pending change; nothing is applied. reason
// is optional ("" omits it). POST /api/v1/governance/changes/{id}/reject.
func (c *Client) RejectGovernanceChange(ctx context.Context, id uuid.UUID, reason string) (GovernanceChange, error) {
	var out GovernanceChange
	body := struct {
		Reason string `json:"reason,omitempty"`
	}{Reason: reason}
	err := c.do(ctx, http.MethodPost, "/api/v1/governance/changes/"+id.String()+"/reject", body, &out)
	return out, err
}

// NoteGovernanceChange sets the note on a pending change: reason (at most 500 characters) and ticket (one
// line, at most 128), both optional. Only the person who proposed the change may, and a second call
// replaces the first. PUT /api/v1/governance/changes/{id}/note.
func (c *Client) NoteGovernanceChange(ctx context.Context, id uuid.UUID, reason, ticket string) (GovernanceChange, error) {
	var out GovernanceChange
	body := GovernanceChangeNote{Reason: reason, Ticket: ticket}
	err := c.do(ctx, http.MethodPut, "/api/v1/governance/changes/"+id.String()+"/note", body, &out)
	return out, err
}

// MoveGovernanceMembership moves membership id to the unit unitID. PUT
// /api/v1/governance/memberships/{id}. A move the server holds for approval
// comes back as the pending change and a zero membership.
func (c *Client) MoveGovernanceMembership(ctx context.Context, id, unitID uuid.UUID) (GovernanceMembership, *GovernanceChange, error) {
	var out GovernanceMembership
	body := struct {
		UnitID uuid.UUID `json:"unit_id"`
	}{UnitID: unitID}
	pending, err := c.doPending(ctx, http.MethodPut, "/api/v1/governance/memberships/"+id.String(), body, &out)
	return out, pending, err
}

// PromoteGovernanceMembership makes the legacy membership id a context, so
// the person may run in its unit beside their others. POST
// /api/v1/governance/memberships/{id}/promote. A promotion the server holds
// for approval comes back as the pending change and a zero membership.
func (c *Client) PromoteGovernanceMembership(ctx context.Context, id uuid.UUID) (GovernanceMembership, *GovernanceChange, error) {
	var out GovernanceMembership
	pending, err := c.doPending(ctx, http.MethodPost, "/api/v1/governance/memberships/"+id.String()+"/promote", nil, &out)
	return out, pending, err
}

// GovernanceCheckRequest is POST /api/v1/governance/check's body: a person's
// claims, and optionally one of their units (by id or exact name) to answer
// Effective for instead of the home one.
type GovernanceCheckRequest struct {
	UserSubjects []string `json:"user_subjects,omitempty"`
	Groups       []string `json:"groups,omitempty"`
	UserType     string   `json:"user_type,omitempty"`
	RunIn        string   `json:"run_in,omitempty"`
}

// GovernanceUnitLink is one unit of a path.
type GovernanceUnitLink struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// GovernanceCheckContext is one unit the person may run in; Path is the unit
// and those above it, leaf first.
type GovernanceCheckContext struct {
	UnitID   uuid.UUID            `json:"unit_id"`
	UnitName string               `json:"unit_name"`
	Home     bool                 `json:"home"`
	Legacy   bool                 `json:"legacy"`
	Path     []GovernanceUnitLink `json:"path"`
}

// GovernanceDormantMembership is a legacy membership another one outranks for
// the person: it places them nowhere.
type GovernanceDormantMembership struct {
	MembershipID uuid.UUID `json:"membership_id"`
	UnitID       uuid.UUID `json:"unit_id"`
	UnitName     string    `json:"unit_name"`
}

// GovernanceEffectiveWalls is one context's resolved walls and which layer set
// each knob: Provenance is the leaf-level answer a run gets, PathProvenance
// which unit on the path changed each value.
type GovernanceEffectiveWalls struct {
	Ceiling        types.RunPolicySpec         `json:"ceiling"`
	Limits         GovernanceLimits            `json:"limits"`
	Provenance     map[string]PolicyProvenance `json:"provenance"`
	PathProvenance map[string]PolicyProvenance `json:"path_provenance"`
}

// GovernanceCheckResult is POST /api/v1/governance/check's answer: the home
// unit (zero for the Default unit) and the tier that matched it, every context,
// the dormant memberships, and the walls of the context asked for or the home
// one.
type GovernanceCheckResult struct {
	UnitID      uuid.UUID                     `json:"unit_id,omitzero"`
	UnitName    string                        `json:"unit_name,omitempty"`
	MatchedTier CapabilitySubjectType         `json:"matched_tier,omitempty"`
	Contexts    []GovernanceCheckContext      `json:"contexts"`
	Dormant     []GovernanceDormantMembership `json:"dormant"`
	Effective   *GovernanceEffectiveWalls     `json:"effective"`
	// PortalPinsNotIncluded is true when a previewed subject is an issuer portal's person: the answer
	// leaves out the portal's unit pin, so a run through the portal may land elsewhere.
	PortalPinsNotIncluded bool `json:"portal_pins_not_included,omitempty"`
}

// CheckGovernance answers which units a person with req's claims may run in,
// and the walls of one. POST /api/v1/governance/check.
func (c *Client) CheckGovernance(ctx context.Context, req GovernanceCheckRequest) (GovernanceCheckResult, error) {
	var out GovernanceCheckResult
	err := c.do(ctx, http.MethodPost, "/api/v1/governance/check", req, &out)
	return out, err
}

// GovernanceDryRun reports what a drafted write would change, writing nothing.
// body carries a target: boundary (the boundary document; also a body with no
// target), unit (a unit write body plus its id) or membership_move ({id,
// unit_id}). The report's shape follows the target. POST
// /api/v1/governance/dry-run.
func (c *Client) GovernanceDryRun(ctx context.Context, body json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodPost, "/api/v1/governance/dry-run", body, &out)
	return out, err
}
