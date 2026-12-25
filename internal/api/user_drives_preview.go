// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// POST /drives/preview — the ADMIN's answer to "whose drive resolves for these
// claims, and would it actually mount".
//
// Split out of user_drives_resolve.go when that file crossed the 1000-line
// ceiling scripts/check-file-size.sh holds, at the seam its own banner already
// drew: everything here is the preview ENDPOINT (its response shape, its
// warning, its three gates), and everything left behind is the resolver the
// launch path and GET /me share with it. The parity guard
// (TestDriveDoorsAnswerOverTheSameSentinels) reads writeDriveError and
// driveUnavailableReason out of the resolver file, which is why those two stayed
// there rather than travelling with the surface that writes one of them.
package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// POST /drives/preview

// userDrivePreviewResponse names the drive a principal carrying those claims
// would mount, the TIER of the grant that won, and — the field an admin
// actually came for — the exact OBJECT NAME, so the offboarding runbook's
// `docker volume rm` / `kubectl delete pvc` can be copied rather than computed
// from a hash by hand.
//
// Every field is omitempty and an empty object is the answer for "no grant
// matched", the same additive/absent doctrine governancePreviewResponse
// follows: an absent key already decodes as "no drive" in the TS mirror, while
// "" would be a value the console then has to special-case.
type userDrivePreviewResponse struct {
	DriveName   string                      `json:"drive_name,omitempty"`
	MatchedTier types.CapabilitySubjectType `json:"matched_tier,omitempty"`
	HomeName    string                      `json:"home_name,omitempty"`
	ObjectName  string                      `json:"object_name,omitempty"`
	SizeMiB     int                         `json:"size_mib,omitempty"`
	Writable    bool                        `json:"writable,omitempty"`
	Enforcement types.StorageEnforcement    `json:"enforcement,omitempty"`
	// Paused: the matched allocation is disabled, so nothing above it is derived
	// and nothing would mount.
	Paused bool `json:"paused,omitempty"`
	// HomeSubject is WHICH of the submitted claims the home above was derived
	// from — driveHomeSubject's positional pick, made visible.
	//
	// It exists because this endpoint's request cannot label a claim: the
	// console sends one kind-less box, and the resolver reads position (the
	// caller's stable subject first, their email last). So an admin who pasted
	// only an address against a `hash` or `sub` drive gets a perfectly
	// well-formed object name that no run will ever mount — derived from the
	// address, where the run derives from the sign-in subject. Naming the claim
	// the answer keys on is what makes that visible instead of confidently
	// wrong. Absent on a paused row, where nothing is derived at all.
	HomeSubject string `json:"home_subject,omitempty"`
	// Warning is a SERVER-composed hint about the REQUEST, not a refusal and not
	// canon: the preview is a typing surface, and the shape above is the mistake
	// it is easiest to make and hardest to notice. It is deliberately NOT one of
	// §7's frozen strings — those are the member's doors, and this is an
	// admin's typo — so the console may render it verbatim without a new key.
	Warning string `json:"warning,omitempty"`
	// PlacementEligible and MountsFrom are the matched drive's, as GET /drives
	// answers them (M10): read off the drive, never the admin's own context.
	PlacementEligible bool   `json:"placement_eligible,omitempty"`
	MountsFrom        string `json:"mounts_from,omitempty"`
}

// drivePreviewWarning is the one request-shape hint the preview offers: the answer keys on the SIGN-IN
// SUBJECT and the admin appears to have pasted an address first. Keyed on `hash`/`sub` only, the two
// templates driveHomeSubject answers with users[0]; `email_local` reads the LAST claim, so an address-first
// preview is right for it and a warning there would train an admin to ignore the field. It looks at the
// claim's SHAPE, which the resolver refuses to do on purpose: a shape guess inside the resolver would compete
// with the ordering it ranks by, while on an advisory string it competes with nothing. It never changes the
// answer above it.
func drivePreviewWarning(tmpl types.HomeTemplate, users []string) string {
	if tmpl == types.HomeTemplateEmailLocal || len(users) == 0 || !strings.Contains(users[0], "@") {
		return ""
	}
	return "the directory name keys on the sign-in subject; paste it first"
}

// handlePreviewUserDrive answers "which drive would a principal carrying these claims mount, and what would
// it be called" by running THE resolver, the identical resolveUserDriveFor call enforcement takes: a second
// copy of the precedence rule is a second answer, and a drifted preview is confidently wrong.
// The resolver is not the whole enforcement path, so its other gates run too, in launch's own order and words:
// (0) the org switch (storage.user_drive.disabled, errDrivesDisabled, 422 REFUSED_BACKEND with the door's own
// bytes), ahead of the door because with drives off nobody was denied; (1) THE DOOR for the PREVIEWED claims,
// not the admin (driveDoorShut), so a 403 beats a 500 or an allocation 422; (2) the unanswerable group tier,
// where no `groups` at all takes driveWithUnusableGroups, as launch does; (3) driveIsMountableHere's
// decision, so a share whose home does not exist is not previewed as mountable. driveMountFor's NARROWING arm
// is absent (no run request). Not audited, and the whole request is marked a DISPLAY READ once, here
// (withDisplayRead): else an admin previewing carol's drive would write an authz.denied naming the ADMIN as
// the refused principal.
func (s *Server) handlePreviewUserDrive(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(withDisplayRead(r.Context()))
	var req governancePreviewRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	users, msg := normalizeGovernancePreviewClaims(req.UserSubjects, "user_subjects")
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernancePreviewClaimsInvalid, msg)
		return
	}
	// A claims-less preview is a 400 about the REQUEST, and it must not be
	// allowed to fall through: the resolver's step 2 answers "no subjects, no
	// drive", which would render here as the empty object — "nobody is
	// allocated this" — for a question nobody actually asked. Groups alone
	// cannot be previewed either, because a home name is derived from a USER
	// claim and a group-tier match with no claim to name a directory after has
	// no object name to show.
	//
	// The ADMIN's voice, not §7.7's: these refusals are the member's doors, and
	// answering an admin's empty form with one would put a member-facing
	// sentence on a screen no member can reach.
	if len(users) == 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonUserDrivePreviewNoClaims, "user_subjects: at least one claim is needed to derive the directory name")
		return
	}
	groups, msg := normalizeGovernancePreviewClaims(req.Groups, "groups")
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonGovernancePreviewClaimsInvalid, msg)
		return
	}
	// (0) the org switch, ahead of the door — the launch path's own order, and
	// the order is the argument: storage.user_drive.disabled is a 422 about the
	// DEPLOYMENT and DenyUserDrive is a 403 about one member, so a deployment
	// with drives switched off must answer 422 rather than tell an admin that a
	// profile denied somebody. driveSizeCeilingFor raises it (errDrivesDisabled)
	// from the one read of the org half all three surfaces share; the deployment
	// half of the ceiling comes back with it, and the previewed principal's half
	// is folded in below once the door has named it. Two site-config reads on a
	// display endpoint would be the alternative, and this is the cheaper one.
	ceiling, err := s.driveSizeCeilingFor(r.Context(), 0)
	if err != nil {
		writeDriveError(w, r, err)
		return
	}
	// (1) The door, for the claims that were TYPED — the launch path's second
	// gate, in the launch path's own words.
	userType := strings.TrimSpace(req.UserType)
	previewed, open := s.drivePreviewDoorIsOpen(w, r, users, groups, userType)
	if !open {
		return
	}
	// (1b) The PREVIEWED principal's half, read off the door's OWN resolve — the
	// number the launch path clamps with, so the two surfaces print one size.
	ceiling.ProfileMiB = previewed.Limits.MaxDriveSizeMiB
	// (2) The resolver, taking the unusable-groups arm when the request cannot
	// answer the group tier at all.
	resolved, err := s.previewResolveUserDrive(r.Context(), users, groups, userType, ceiling)
	if err != nil {
		writeDriveError(w, r, err)
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusOK, userDrivePreviewResponse{})
		return
	}
	// (3) And would it bind here: driveIsMountableHere's own DECISION (driveBindFailureHere), written WITHOUT its
	// refusal writer. Skipped for a PAUSED row, where nothing above it was derived and there is no object name to
	// stat. The decision, not the refusal: a preview is a DISPLAY READ by an admin about somebody else, and
	// routing it through refuseDrive would count wardyn_drive_refusals_total and log "a run was refused its
	// drive" for a run that never existed. The BODY is unchanged (driveBindFailure.body() is the one spelling
	// both audiences write), so an admin reads the sentence the member reads.
	if !resolved.Paused && !s.drivePlacedForPreview(r.Context(), resolved.Drive) {
		if f := s.driveBindFailureHere(r.Context(), *resolved, drivePlace{}); f != nil {
			// #656: the same reason the real enforcement door would send
			// (refuseDrive) — this IS that door's verdict, just written by the
			// admin preview instead of a launch, so the class is identical.
			writeErrorReason(w, f.status, f.reason, f.body())
			return
		}
	}
	// The SAME positional pick newResolvedDrive made, read back rather than
	// re-derived — a second copy of driveHomeSubject's rule here would be the
	// preview drifting from enforcement in the one field that exists to say
	// what enforcement did.
	homeSubject := driveHomeSubject(resolved.Drive.HomeTemplate, users)
	if resolved.Paused {
		homeSubject = ""
	}
	// A host_path object name is a path under the drive's host_root, which only
	// a super admin is shown (GET /drives withholds it from a security admin for that reason);
	// this route is also on the security tier, so it answers that tier without it.
	objectName := resolved.ObjectName
	if !types.DriveObjectNamedByWardyn(resolved.Drive.Backend) && !s.isOperator(r.Context()) {
		objectName = ""
	}
	writeJSON(w, http.StatusOK, userDrivePreviewResponse{
		DriveName:         resolved.Drive.Name,
		MatchedTier:       resolved.Tier,
		HomeName:          resolved.HomeName,
		ObjectName:        objectName,
		SizeMiB:           resolved.SizeMiB,
		Writable:          resolved.Writable,
		Enforcement:       resolved.Enforcement,
		Paused:            resolved.Paused,
		HomeSubject:       homeSubject,
		Warning:           drivePreviewWarning(resolved.Drive.HomeTemplate, users),
		PlacementEligible: types.PlacementEligible(resolved.Drive.Backend),
		MountsFrom:        s.driveMountsFrom(r.Context(), resolved.Drive),
	})
}

// drivePreviewDoorIsOpen runs the profile DOOR against the claims an admin typed, writing the launch path's
// own 403 and returning false once it has.
// The launch door keys on the CALLER (userDriveDoorRefusal -> driveDoorProfile, which exempts an operator);
// here the caller is always an admin, so asking about the caller would answer "open" for the wrong principal.
// The ceiling is resolved for the PREVIEWED claims and only the shared predicate (driveDoorShut) is asked.
// SAME BYTES as the launch refusal (driveDeniedByUnitMsg).
// A store failure is a 500, never "the door is open": ceilingFromUnit's ordering rule, reused, since a failed
// resolve also returns a nil profile and would fail open on exactly the deployment whose database is unhappy.
// An empty `groups` is the unanswerable group tier here too (previewResolveUserDrive ->
// driveWithUnusableGroups): launch resolves through effectiveCeiling, which takes ceilingWithUnusableGroups on
// a stale snapshot, and a preview has none. It hands the ceiling back so the preview's size clamps to the
// same MaxDriveSizeMiB launch applies (driveSizeCeiling) without a second resolve.
func (s *Server) drivePreviewDoorIsOpen(w http.ResponseWriter, r *http.Request, users, groups []string, userType string) (governanceCeiling, bool) {
	// A build with no store holds no profiles, so there is no door — the same
	// short-circuit resolveUserDrive's step 1 makes, and it has to be here too
	// because this gate runs BEFORE the resolver.
	if s.cfg.Store == nil {
		return governanceCeiling{}, true
	}
	deployment := governanceCeiling{Spec: s.cfg.DefaultPolicy.Clone()}
	ceiling, err := deployment, error(nil)
	if len(groups) == 0 {
		ceiling, err = s.ceilingWithUnusableGroups(r.Context(), users, userType, deployment)
	} else {
		ceiling, err = s.contextCeiling(r.Context(), contextQuery{users: users, groups: groups, userType: userType}, contextChoice{}, deployment)
	}
	if err != nil {
		writeCeilingError(w, r, err)
		return governanceCeiling{}, false
	}
	if name, shut := driveDoorShut(ceiling); shut {
		writeErrorReason(w, http.StatusForbidden, reasonUserDriveDeniedByUnit, driveDeniedByUnitMsg(name))
		return governanceCeiling{}, false
	}
	return ceiling, true
}

// previewResolveUserDrive is the preview's entrance to the resolver, and the one place it differs from
// resolveUserDrive: enforcement decides whether the group tier can be evaluated from the caller's SNAPSHOT,
// and a preview has only the two lists an admin typed.
// An empty `groups` is therefore the preview's unusable snapshot: a group-tier grant could outrank whatever
// the user and `all` tiers matched. driveWithUnusableGroups is the identical function launch takes, with the
// identical scoping: a user-tier row settles it whatever the groups (paused included), a deployment with no
// group-tier grants has nothing to hide, and anything else is the 403 rather than a guess.
// It is NOT "this person is in no groups": a caller who really is in none sends `groups: []` and gets the
// refusal, the honest answer to a request that cannot tell the two apart; the console sends it
// when no role or group line was typed (drivePreviewClaims).
func (s *Server) previewResolveUserDrive(ctx context.Context, users, groups []string, userType string, ceiling driveSizeCeiling) (*types.ResolvedDrive, error) {
	// The nil-store guard resolveUserDriveFor already keeps, repeated for the
	// arm below it: driveWithUnusableGroups is written for the enforcement path,
	// where resolveUserDrive has already short-circuited a store-less build, and
	// the ~30 nil-store doubles in this package must not start panicking because
	// the preview grew a second entrance to it.
	if s.cfg.Store == nil {
		return nil, nil
	}
	if len(groups) == 0 {
		return s.driveWithUnusableGroups(ctx, users, userType, ceiling)
	}
	return s.resolveUserDriveFor(ctx, users, groups, userType, ceiling)
}
