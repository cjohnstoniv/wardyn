// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// grant writes

// userDriveGrantRequest is POST /drives/grants's body. The natural key
// (subject_type, subject) is what a caller names; the row's id and provenance
// are server-assigned. An ALIAS of the public SDK's client.DriveGrantRequest,
// not a hand-maintained copy — the alias discipline the other request DTOs
// already follow (dto_alias_test.go pins it at compile time); the full field
// documentation, including why WritableOverride, HomeOverride and Enabled are
// all TRI-STATE pointers, lives there.
type userDriveGrantRequest = client.DriveGrantRequest

// handleUpsertUserDriveGrant allocates one drive to one subject and REPLACES
// the subject's allocation: re-allocating repoints the subject's row rather than
// accumulating a second, so the admin's last write decides which drive they
// get. With `additional` the drive is allocated beside the subject's others
// instead (writeUserDriveGrant; migration 0169 keys on subject and drive).
//
// 201 for a genuinely new allocation, 200 when an existing one was repointed —
// the same created/updated signal handleUpsertGovernanceMembership gives,
// derived the same way (the store returns the EXISTING row's id on a conflict,
// never the candidate's). operatorOnly (routes.go).
func (s *Server) handleUpsertUserDriveGrant(w http.ResponseWriter, r *http.Request) {
	var req userDriveGrantRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	homeOverrideStated := req.HomeOverride != nil
	g := types.UserDriveGrant{
		SubjectType:      req.SubjectType,
		Subject:          req.Subject,
		DriveID:          req.DriveID,
		Priority:         req.Priority,
		SizeMiBOverride:  req.SizeMiBOverride,
		WritableOverride: req.WritableOverride,
		MembersCanWrite:  req.MembersCanWrite,
		Enabled:          req.Enabled == nil || *req.Enabled,
	}
	if homeOverrideStated {
		g.HomeOverride = *req.HomeOverride
	}
	// Shape first (types.ValidateUserDriveGrant owns the subject hygiene and the
	// user-tier-only home_override rule), then the row is what the store sees.
	if err := types.ValidateUserDriveGrant(&g); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonUserDriveGrantInvalid, "invalid allocation: "+err.Error())
		return
	}
	if s.refuseMemberOwned(w, r, g.DriveID) {
		return
	}
	// The org switch and the deployment ceiling, the same pair the drive write
	// meets, against the OVERRIDE — which is the only size this row carries. The
	// drive's own size was held to the ceiling when it was authored; a grant that
	// states no override inherits it and has no number of its own to refuse.
	if code, reason, msg := s.userDriveWriteRefusal(r.Context(), g.SizeMiBOverride); msg != "" {
		writeErrorReason(w, code, reason, msg)
		return
	}
	// The group subject, held to the SAME rule as the other two tables written
	// against one (validateCapabilityGrant, validateGovernanceMembership). It is
	// applied HERE rather than inside types.ValidateUserDriveGrant because
	// internal/types must not import internal/auth/oidc, and a hand-copied
	// second spelling of the snapshot rule is exactly the drift these three
	// boundaries keep having.
	//
	// Two failures, and the second is the worse one. A group name the snapshot
	// can never carry — "équipe-fr", "инженеры" — was stored verbatim and
	// matched nobody: an allocation an admin can see on the allocations screen
	// that no member will ever mount. And ValidateUserDriveGrant's plain
	// strings.ToLower FOLD-ESCALATES: U+212A KELVIN SIGN folds to ASCII 'k' and
	// U+0130 to ASCII 'i', so "Kubernetes-admins" (crafted K) was stored as
	// "kubernetes-admins" and "İnfra" as "infra" — binding a drive, with its
	// size and writability, to a REAL group the operator never named. That is a
	// widening, not an inert row, and it is why the guard has to precede the
	// fold rather than follow it (which is what CanonicalGroupSubject does).
	if g.SubjectType == types.CapabilitySubjectGroup {
		subject, ok := types.CanonicalGroupSubject(req.Subject)
		if !ok {
			writeErrorReason(w, http.StatusBadRequest, reasonUserDriveGrantInvalid, "invalid allocation: subject: must be printable ASCII — a group subject is matched against the login-time group snapshot, which carries printable ASCII only, so this value can never match anyone")
			return
		}
		g.Subject = subject
	}
	if !s.userTypeSubjectExists(w, r, g.SubjectType, g.Subject) || !s.teamDriveGrantAllowed(w, r, g) {
		return
	}
	// The backend-aware home check, run at the moment the admin types it rather
	// than at every launch afterwards.
	//
	// types.ValidateUserDriveGrant holds only the grant ROW, so it cannot see
	// which substrate the drive it points at lands on, and it applies the DOCKER
	// segment rule as the looser of the two (its own comment says so). A k8s
	// backend enforces DNS-1123: no `_`, no trailing `-` or `.`. So
	// home_override="bob_smith" on a k8s_pvc drive was accepted 201 with a
	// drive.grant.write audit row, and then EVERY launch by that member resolved
	// errDriveUnmountable and answered 422 while /me reported
	// user_drive_unavailable="unmountable" — the admin's only signal was a
	// member complaining.
	//
	// The system already knows the backend here; it just was not asked. Asked
	// now, through the resolver's OWN predicate (types.DriveHomeName), so the
	// write boundary and the resolve boundary cannot answer differently — a
	// second copy of the rule is how they diverged in the first place.
	//
	// The subject is irrelevant and passed empty deliberately: DriveHomeName
	// SHORT-CIRCUITS on a non-empty override, checking it and returning before
	// any template or subject is read.
	//
	// The read also gives the 404 arm below a REASON rather than a dependency on
	// the FK: an unknown drive_id is now named here.
	if strings.TrimSpace(g.HomeOverride) != "" {
		d, derr := s.cfg.Store.GetUserDrive(r.Context(), g.DriveID)
		if notFoundIf(w, derr, "user drive", reasonUserDriveNotFound) {
			return
		}
		if derr != nil {
			writeServerError(w, r, "get user drive", derr)
			return
		}
		if _, herr := types.DriveHomeName(d, "", g.HomeOverride); herr != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonUserDriveGrantInvalid, "invalid allocation: "+herr.Error())
			return
		}
	}
	g.ID = uuid.New()
	g.CreatedBy = principalFromRequest(r)
	upsert := s.upsertUserDriveGrantAs
	if g.SubjectType == types.DriveSubjectPortal {
		upsert = s.upsertPortalDriveGrant
	}
	saved, removed, done, err := upsert(w, r, g, homeOverrideStated, req.Additional)
	if done {
		return
	}
	// ErrNotFound here is the FK refusing an unknown drive_id — a 404 naming the
	// drive, not a 500, and not a silent no-op.
	if notFoundIf(w, err, "user drive", reasonUserDriveNotFound) {
		return
	}
	// ErrConflict here is the ONE uniqueness rule the natural key does not
	// carry: another subject already holds this drive with this home_override.
	// A directory name is ONE PERSON'S — which is exactly why a group or all
	// row may not carry one — and on a managed drive it is the last way left to
	// point two people at one object Wardyn itself creates.
	//
	// The message names NO subject, for handleDeleteUserDrive's reason: the
	// allocations table the admin is looking at already lists every override,
	// and a name read here would be a second, later answer from a read the
	// refusal does not need.
	if errors.Is(err, store.ErrDriveGrantTeamRule) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveGrantConflict, driveGrantTeamChangedMsg)
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveGrantConflict, driveGrantConflictMsg(g, homeOverrideStated))
		return
	}
	if err != nil {
		writeServerError(w, r, "upsert user drive grant", err)
		return
	}
	status := http.StatusCreated
	if saved.ID != g.ID {
		status = http.StatusOK
	}
	// home_override_set rather than the value: the override is a person's
	// directory NAME on a corporate share, which is their username as often as
	// not. Whether an admin pinned one is the governance fact; what they pinned
	// it to is in the row, readable by anyone who may read the row.
	data := map[string]any{
		"subject_type":      saved.SubjectType,
		"subject":           saved.Subject,
		"drive_id":          saved.DriveID,
		"priority":          saved.Priority,
		"size_mib_override": saved.SizeMiBOverride,
		"writable_override": saved.WritableOverride,
		"home_override_set": saved.HomeOverride != "",
		"enabled":           saved.Enabled,
	}
	if saved.MembersCanWrite {
		data["members_can_write"] = true
	}
	// A replacing write that took drives away from the subject says which.
	if len(removed) > 0 {
		data["removed_drive_ids"] = removed
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"drive.grant.write", saved.ID.String(), "success", mustJSON(data)))
	writeJSON(w, status, saved)
}

// handleDeleteUserDriveGrant removes one allocation by id (204), 404 when
// unknown. This is the product-side half of OFFBOARDING — and the half that
// deletes no data, which is why the audit row carries the drive's declared
// `reclaim` intent: the log then says what the operator was told to do about
// the directory this row was the last pointer to. operatorOnly (routes.go).
func (s *Server) handleDeleteUserDriveGrant(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "user drive allocation")
	if !ok {
		return
	}
	// The DELETE hands back the row it removed, so the audit row is written from
	// the thing that was actually deleted rather than from a read taken beside
	// it — avoiding a ListUserDriveGrants scan for one id that would have to
	// load every allocation in the deployment to describe one, and could
	// describe a row a concurrent write had since changed.
	deleted, err := s.cfg.Store.DeleteUserDriveGrant(r.Context(), id)
	if notFoundIf(w, err, "user drive allocation", reasonUserDriveAllocationNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "delete user drive grant", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"drive.grant.delete", id.String(), "success", s.userDriveGrantAuditData(r, deleted)))
	w.WriteHeader(http.StatusNoContent)
}

// userDriveGrantAuditData renders the deleted allocation's subject and its
// drive's reclaim intent for the audit row above.
//
// GetUserDrive is still read here, and stays: `reclaim` is the field that makes
// this row worth writing — it is what tells the offboarding runbook whether the
// directory this binding was the last pointer to should be kept or reclaimed —
// and it lives on the DRIVE, which the deleted grant only names by id. The read
// is best-effort: it happens after the delete succeeded, and a lookup failure
// must degrade the row's detail rather than turn a good delete into a 500.
func (s *Server) userDriveGrantAuditData(r *http.Request, g types.UserDriveGrant) []byte {
	out := map[string]any{
		"subject_type": g.SubjectType,
		"subject":      g.Subject,
		"drive_id":     g.DriveID,
	}
	if d, err := s.cfg.Store.GetUserDrive(r.Context(), g.DriveID); err == nil {
		out["drive"] = d.Name
		out["reclaim"] = d.Reclaim
	}
	return mustJSON(out)
}
