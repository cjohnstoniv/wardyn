// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// /me

// meUserDrive is the /me.user_drive object: what the caller would mount if they asked for it on their next run, or nil when they
// would mount nothing. It is the MEMBER's view of the same resolution the run path takes, keyed on the resolver rather than on
// role: a security admin's own drive resolves like a member's, because a drive is per-principal, not per-tier. An operator with
// no per-human subjects (admin token, local mode) resolves to nil, the resolver's own step 2.
// It carries no door field, deliberately. This object means ONE thing, "what is allocated to you", and the door is a property of
// the caller's PROFILE, not of the allocation. Folding them would make the two states that matter inexpressible: a member who is
// denied with no allocation would look like one who simply has none, the pair the console has to tell apart. The door rides
// beside it as /me.user_drive_denied_by_unit.
type meUserDrive struct {
	Name        string                   `json:"name"`
	Backend     types.DriveBackend       `json:"backend"`
	SizeMiB     int                      `json:"size_mib,omitempty"`
	Writable    bool                     `json:"writable"`
	Enforcement types.StorageEnforcement `json:"enforcement"`
	HomeName    string                   `json:"home_name,omitempty"`
	// Paused: allocated, disabled by an admin — the chip says so and the New Run
	// card renders the paused line where the checkbox would be.
	Paused bool `json:"paused,omitempty"`
	// PlacementEligible: a share, which can be reached from more than one place
	// (#113); MountsFrom is where it mounts from, printed as it is (M10).
	PlacementEligible bool   `json:"placement_eligible"`
	MountsFrom        string `json:"mounts_from,omitempty"`
}

// resolveMeUserDrive answers the /me.user_drive field, or nil. Every failure is nil, the one place in this feature where failing
// quiet is right: /me is a display read whose other fields the console needs to render at all, so a store hiccup must degrade the
// drive chip rather than 500 the endpoint and log the human out of their console. The ENFORCEMENT path (seedRequestDrives) makes
// the opposite choice for the same error: mounting nothing where an admin allocated something is a data loss.
// A bare nil is not enough. The three states the launch path refuses with 403, 422 and 500 would arrive as the SAME
// `{"user_drive":null}` an unallocated member gets, so the member could never reach the refusal naming their remedy and an
// admin-fixable home name would look like "you have no allocation". The reason string is the second half of the answer, on the
// wire, as the door already is as its own sibling key.
func (s *Server) resolveMeUserDrive(r *http.Request) (*meUserDrive, string) {
	// A display read (withDisplayRead, user_drives_resolve.go). The same
	// argument the paragraph above makes about the metric and the WARN, applied
	// to the audit row the stale-snapshot refusal now writes: a poll on a timer
	// is not a denial, and an operator counting denials must not be counting
	// page views. The refusal itself is unchanged — this still answers
	// groups_snapshot_stale on the wire.
	ctx := withDisplayRead(r.Context())
	// The ceiling the door check reads, for the clamp's per-principal half — the
	// same MaxDriveSizeMiB the launch path applies, so the number on the card is
	// the number a run gets. It costs no extra read: the per-request ceiling memo
	// is installed by the auth middleware, so this and userDriveDeniedByUnit's
	// own resolve are one.
	//
	// Best-effort, and safely so: a ceiling that cannot be resolved makes the DOOR
	// unknown one line later in /me, which suppresses the whole allocation — so an
	// unclamped size can never reach the wire through this arm, and answering the
	// resolver's own error here would only replace that specific reason with a
	// vaguer one.
	profileMaxDriveMiB := 0
	if ceiling, cerr := s.effectiveCeiling(ctx); cerr == nil {
		profileMaxDriveMiB = ceiling.Limits.MaxDriveSizeMiB
	}
	// The org switch is in here too (errDrivesDisabled, raised by
	// driveSizeCeilingFor — the one read of storage.user_drive all three surfaces
	// share). It was read in three places and asked at none of the member's own:
	// /me shipped a fully populated allocation beside an empty
	// user_drive_unavailable on a deployment whose launch path answers 422
	// "drives are disabled for this deployment", so the New Run card drew the
	// checkbox and its writable sentence for a mount the create path refuses. It
	// arrives as an ERROR rather than as a fourth branch written out here
	// precisely so a surface added later cannot forget to ask.
	resolved, err := s.resolveUserDrive(ctx, profileMaxDriveMiB)
	if err != nil {
		return nil, driveUnavailableReason(err)
	}
	if resolved == nil {
		return nil, "" // answered, and the answer is "no allocation"
	}
	// Would it actually bind here. driveIsMountableHere ran at the launch door and the ADMIN preview but not on the member's own
	// surface, so /me offered a mountable-looking allocation for a drive this deployment refuses 422 at launch, and the New Run
	// card drew the checkbox for a mount the create path would reject.
	// The decision, not the refusal (driveBindFailureHere): a /me poll is a display read on a timer, so running the writer, even
	// against a throwaway ResponseWriter, would inflate wardyn_user_drive_refused_total and fill the log with WARNs for a member
	// who never asked for a run. Skipped for a paused row, as the preview does: nothing was derived, there is no object name to
	// stat, and "paused" is already the answer.
	// The existing `unmountable` token, not a new one: it already means "an allocation EXISTS and cannot be mounted ... 422 at
	// launch, and the one state whose remedy is an admin's". The 503 arm (the runner could not be asked) is not about the drive,
	// so it takes `unavailable`, matching writeDriveError's status mapping.
	if !resolved.Paused {
		if f := s.driveBindFailureHere(ctx, *resolved, drivePlace{}); f != nil {
			if f.status == http.StatusServiceUnavailable {
				return nil, driveUnavailableUnknown
			}
			return nil, driveUnavailableUnmountable
		}
	}
	return &meUserDrive{
		Name:        resolved.Drive.Name,
		Backend:     resolved.Drive.Backend,
		SizeMiB:     resolved.SizeMiB,
		Writable:    resolved.Writable,
		Enforcement: resolved.Enforcement,
		HomeName:    resolved.HomeName,
		Paused:      resolved.Paused,
		// The drive's own backend, never a placement or runner the caller is on.
		PlacementEligible: types.PlacementEligible(resolved.Drive.Backend),
		MountsFrom:        s.driveMountsFrom(ctx, resolved.Drive),
	}, ""
}

// userDriveDeniedByUnit names the profile whose DenyUserDrive door is shut for this caller, or "" when the door is open: the /me
// sibling field user_drive_denied_by_unit. A string, not a bool, because the member-facing sentence quotes the profile by name.
// Independent of the allocation: a member with no drive AND a shut door is a distinct state (asking an admin for an allocation
// would not help), which a field folded into user_drive could not say.
// The second return is "I cannot answer the door", covering TWO causes that must not read as an open door: a ceiling that could
// not be resolved, and a shut door under a profile with no name to quote. It is the reason, not a bool, so the ceiling's own
// groups_snapshot_stale reaches the wire: /me must not say governance_unavailable ("wait for an operator") while POST /runs says
// 403 groups_snapshot_stale ("sign in again").
// It reads driveDoorProfile, the SAME predicate userDriveDoorRefusal enforces with (operator exempt, unassigned member has no
// door). An unresolvable ceiling reports "" for resolveMeUserDrive's own reason: /me is a display read, and ENFORCEMENT answers
// the same failure with a refusal. The operator short-circuit stays HERE, ahead of the resolve, so a display read costs an
// operator no ceiling round-trip.
func (s *Server) userDriveDeniedByUnit(r *http.Request) (name, unresolved string) {
	if s.runUngoverned(r.Context()) {
		return "", ""
	}
	// A display read, for the reason resolveMeUserDrive states: this is the
	// SECOND deciding site /me reaches, so without the mark here a poll still
	// wrote one authz.denied row even after the drive seam stopped.
	ctx := withDisplayRead(r.Context())
	ceiling, err := s.effectiveCeiling(ctx)
	if err != nil {
		// Unknown is not open. "" on this key is an affirmative promise that no
		// profile shuts the door, and serving it for a ceiling that could not be
		// resolved answers an unknown question permissively — the exact thing
		// writeCeilingError refuses to do at the enforcement door, where this
		// same outage refuses the run. Shipped beside a fully populated
		// user_drive it made /me promise a mountable, writable drive for a
		// create the server would then refuse.
		return "", ceilingUnavailableReason(err)
	}
	// The bool is the decision; discarding it is the same fail-open driveDoorShut's own bool exists to close.
	// governance_units.name is TEXT NOT NULL UNIQUE with no non-empty CHECK, so a profile with DenyUserDrive set and a blank name
	// reports ("", true): the name key would ship "", which the contract reads as "no profile denies you", beside a writable
	// user_drive, while POST /runs answered 403 for a blank profile name.
	// Unnamed-but-shut takes the door-unknown path rather than a new value on either key: the display key cannot say "shut"
	// without a name to quote, so suppress the allocation (the card cannot offer a mount the launch refuses) and let the reason
	// key carry it. A NAMED deny is untouched: it keeps shipping the profile name beside the allocation (an allocation and a door
	// are different facts).
	name, shut := s.driveDoorProfile(ctx, ceiling)
	if shut && name == "" {
		// The ceiling RESOLVED here; what cannot be said is which profile shut
		// the door. governance_unavailable is still the honest token — the
		// answer to "may you mount" is unknown — and it is the one this arm has
		// always produced, so this arm's behaviour is unchanged by the widening
		// above becoming reason-carrying.
		return "", driveUnavailableGovernance
	}
	return name, ""
}

// driveRefusal composes a 422 body in the frozen member voice: lowercase
// opening, prefixed `drive:`, and it names the remedy. One helper so the four
// refusal sites cannot drift into four different tones for one feature.
func driveRefusal(reason string) string {
	return "drive: " + strings.TrimSpace(reason)
}
