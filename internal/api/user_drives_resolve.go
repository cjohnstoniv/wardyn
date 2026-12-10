// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// User-drive resolution: which drive, if any, belongs to the caller, what its per-user object is called, and
// what the size beside it means. It sits beside effectiveCeiling (governance.go): both answer "what does this
// deployment say about THIS principal" through the same capabilitySubjects identity and subject vocabulary, and
// both must fail CLOSED in the same three shapes, so a drive is not the one governed surface that quietly falls
// open when the database hiccups.
// The member never names a path. A run request carries only `drive: {enabled, read_only}`; everything below is
// derived from the authenticated identity, so "mount /home/someone-else" is not a request this surface can express.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errDriveUnmountable is the 422-class resolver failure: a grant DID match, and
// the drive it names cannot be turned into a mount for this principal — the
// home template derived nothing usable from their claims, or an override on the
// row is no longer a valid segment.
//
// It is a distinct sentinel from errGroupsSnapshotStale because the two are
// different answers to the caller: the stale one is "we cannot tell whether you
// have a drive" (403, sign in again), this one is "you are authorized and there
// is simply nothing mountable" (422, no audit) — the split
// denyUserRunQuota already draws between a refusal and an unmet precondition.
// The wrapped cause names the field an admin has to fix.
var errDriveUnmountable = errors.New("drive_unmountable")

// errDriveSubjectUnsupported is errDriveUnmountable for a subject no home is
// derived from (types.DriveSubjectFoldsOntoASCII): every errDriveUnmountable
// answer still applies, and the launch and preview doors name it with
// driveRefusalSubjectUnsupported.
var errDriveSubjectUnsupported = fmt.Errorf("%w", errDriveUnmountable)

// driveSubjectUnsupportedMsg is the member sentence for errDriveSubjectUnsupported.
const driveSubjectUnsupportedMsg = "drive: your sign-in name contains a character this deployment cannot name a drive directory from — " +
	"ask an admin to set your directory name"

// errDrivesDisabled is the ORG SWITCH (storage.user_drive.disabled) reaching the resolver, so the three
// surfaces a drive is answered on cannot disagree about whether this deployment offers drives at all.
// It is a sentinel rather than a third read of provider.Disabled because the switch was read in three places and
// asked at only two (the launch door, seedRequestDrives, and the admin write boundary, userDriveWriteRefusal), so
// GET /me and POST /drives/preview offered an allocation the create path refuses 422. Raising it from
// driveSizeCeilingFor, the ONE read of the org half every surface passes through, makes forgetting it impossible.
// The launch door still asks first, and must: the org switch is a 422 in the REFUSED_BACKEND family while the
// profile door is a 403 with an authz.denied row, so the switch is settled BEFORE the door, or a deployment with
// drives switched off would log a denial naming a member nobody denied. The preview keeps the same order. This
// sentinel is the floor under both, not a replacement for either.
var errDrivesDisabled = errors.New("drives_disabled")

// writeDriveError answers a resolver failure at an HTTP site: 403 for the stale/truncated group snapshot (the
// governance resolver's own sentinel and message: same snapshot, same remedy), 422 for an unmountable drive, 500
// for everything else. 500 is the point of the last arm, as in writeCeilingError: a store failure means the answer
// is unknown, and the zero value would silently mean "you have no drive" for a member who has one.
// driveUnavailableReason names WHY /me could not answer for a caller's drive, in the one shape a wire field may
// carry it: a closed token, never a sentence. It is writeDriveError's switch, in the same order and over the same
// sentinels, because the two answer ONE question at two doors: a new arm in one is a missing arm in the other
// (TestDriveDoorsAnswerOverTheSameSentinels). The tokens are for a CLIENT to branch on; the sentence a member gets
// is still the one writeDriveError writes at the door that refuses them.
func driveUnavailableReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errDrivesDisabled):
		// The existing closed token, deliberately not a fifth one. `unavailable`
		// is what the default arm would have answered anyway, and the console
		// already renders it (NR_UNAVAILABLE) — a new member sentence is a copy
		// change that belongs to the canon sitting, not to this switch, and
		// shipping a token no client branches on yet would only mean the card
		// renders nothing. SITTING ITEM: a drives-are-off member sentence of its
		// own, which is the one thing this arm cannot say today.
		return driveUnavailableUnknown
	case errors.Is(err, errGroupsSnapshotStale):
		return driveUnavailableGroups
	case errors.Is(err, errUserTypeUnknown):
		return driveUnavailableUserType
	case errors.Is(err, errDriveSubjectUnsupported):
		return driveRefusalSubjectUnsupported
	case errors.Is(err, errDriveUnmountable):
		return driveUnavailableUnmountable
	default:
		return driveUnavailableUnknown
	}
}

// ceilingUnavailableReason is driveUnavailableReason's twin for the OTHER half of /me's answer: why the DOOR could
// not be decided. A bare bool cannot carry which remedy applies: a truncated group snapshot fails BOTH resolves, but
// on a deployment that assigns governance by group and allocates drives per USER only the ceiling error knows the
// remedy is the member's own ("sign in again"). Collapsing the two would have /me say governance_unavailable (wait
// for an operator) while POST /runs says 403 groups_snapshot_stale (sign in again).
// Only the refusals about the caller (the stale snapshot, the unknown user type) get their own arm. Everything else
// is governance_unavailable, whose documented meaning is "nothing is wrong with the allocation; what is unknown is
// permission".
func ceilingUnavailableReason(err error) string {
	if errors.Is(err, errGroupsSnapshotStale) {
		return driveUnavailableGroups
	}
	if errors.Is(err, errUserTypeUnknown) {
		return driveUnavailableUserType
	}
	return driveUnavailableGovernance
}

// The closed reason set. `user_drive_unavailable` carries exactly one of these, and "" is the ordinary answer: /me
// could answer, and user_drive says what it answered (an allocation, or null for none).
// driveUnavailableUserType and driveUnavailableUnmountable also reach writeDriveError's wire body, so THEIR literals
// live in reasons_routes.go (TestReasonDocsMatchReasonsGo reads both reasons files). driveUnavailableUnknown and
// driveUnavailableGovernance never leave this GET /me field (writeServerError's generic path carries no reason at
// all), so they stay local and undocumented in the Reason table on purpose: a doc row for a value nothing ever
// sends would collide with ADOEntraFailure's own `unavailable`.
const (
	// driveUnavailableGroups: the caller's group snapshot cannot answer the
	// group tier, so an allocation may exist and be invisible. 403 at launch.
	driveUnavailableGroups = "groups_snapshot_stale"
	// driveUnavailableUnknown: the allocation could not be READ. 500 at launch.
	driveUnavailableUnknown = "unavailable"
	// driveUnavailableGovernance: the caller's CEILING could not be resolved, so
	// whether the door is open is unknown. Distinct from the three above because
	// nothing is wrong with the allocation — what is unknown is permission.
	driveUnavailableGovernance = "governance_unavailable"
)

func writeDriveError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errDrivesDisabled):
		// The same bytes the launch door refuses with (seedRequestDrives composes
		// driveRefusedBackendMsg over driveDisabledMsg), not a paraphrase: an
		// admin previewing why a member cannot mount a drive reads the sentence
		// that member reads. 422, never a 403 — nobody was denied by a profile.
		writeErrorReason(w, http.StatusUnprocessableEntity, driveRefusalDrivesDisabled, fmt.Sprintf(driveRefusedBackendMsg, driveDisabledMsg))
	case errors.Is(err, errGroupsSnapshotStale):
		writeErrorReason(w, http.StatusForbidden, reasonGroupsSnapshotStale, groupsSnapshotStaleMsg)
	case errors.Is(err, errUserTypeUnknown):
		writeErrorReason(w, http.StatusForbidden, driveUnavailableUserType, userTypeUnknownMsg)
	case errors.Is(err, errDriveSubjectUnsupported):
		writeErrorReason(w, http.StatusUnprocessableEntity, driveRefusalSubjectUnsupported,
			strings.TrimPrefix(err.Error(), errDriveUnmountable.Error()+": "))
	case errors.Is(err, errDriveUnmountable):
		// The sentinel's own name is stripped: what is left is the frozen
		// MEMBER sentence (docs/design/user-drives-prompt.md's DRIVE_MEMBER
		// table), and the console renders a server refusal verbatim. The
		// sentinel exists to be matched with errors.Is by the callers above, not
		// to be read by the human this refuses.
		writeErrorReason(w, http.StatusUnprocessableEntity, driveUnavailableUnmountable,
			strings.TrimPrefix(err.Error(), errDriveUnmountable.Error()+": "))
	default:
		writeServerError(w, r, "resolve user drive", err)
	}
}

// the resolver

// resolveUserDrive returns the drive that applies to the caller on ctx, or nil when they have none. Each step is a
// decision rather than a fallback:
//  1. NO STORE or NO SUBJECTS => no drive. An admin token and local mode carry no per-human identity, so an
//     `all`-tier grant would hand every such caller ONE shared directory. An SSO ADMIN resolves like anyone else.
//  2. Unanswerable group snapshot => user-tier only, and a refusal in exactly one shape (driveWithUnusableGroups).
//  3. STORE ERROR => ERROR, never "no drive": a hiccup would drop a member's storage out of a run that then writes
//     its work into a container layer nobody keeps. ErrNotFound => no drive (absent row, absent behaviour).
//
// ponytail: no cache, matching effectiveCeiling's own note. One indexed read
// per resolve; a stale allocation is a correctness bug, not a slow page.
// profileMaxDriveMiB is this caller's GovernanceLimits.MaxDriveSizeMiB, passed in rather than resolved here so the
// PREVIEW, whose subject is not its caller, can hand in the previewed principal's instead of the admin's.
func (s *Server) resolveUserDrive(ctx context.Context, profileMaxDriveMiB int) (*types.ResolvedDrive, error) {
	if s.cfg.Store == nil {
		return nil, nil
	}
	subj, err := s.callerSubjects(ctx)
	if err != nil {
		return nil, err
	}
	if len(subj.users) == 0 {
		return nil, nil
	}
	ceiling, err := s.driveSizeCeilingFor(ctx, profileMaxDriveMiB)
	if err != nil {
		return nil, err
	}
	// Truncated counts as stale, the same rule effectiveCeiling applies:
	// the group snapshot is sorted and cut at the cookie byte cap, so a member
	// in enough groups holds one that is present, non-nil and INCOMPLETE — and
	// the group whose grant carries their drive is exactly as likely to be
	// missing as any other.
	if subj.stale || oidcGroupsTruncatedFromContext(ctx) {
		return s.driveWithUnusableGroups(ctx, subj.users, subj.userType, ceiling)
	}
	return s.resolveUserDriveFor(ctx, subj.users, subj.groups, subj.userType, ceiling)
}

// driveWithUnusableGroups is step 3: the caller's group identity cannot be
// evaluated, so resolve on their user subjects and type alone and let
// selectByTier's one stale rule decide whether that answer is trustworthy
// (target runs.drive, matching userDriveDoorRefusal, the other refusal this seam
// writes). The drive preview enters here too.
func (s *Server) driveWithUnusableGroups(ctx context.Context, users []string, userType string, ceiling driveSizeCeiling) (*types.ResolvedDrive, error) {
	type pick struct {
		d *types.UserDrive
		g *types.UserDriveGrant
	}
	p, tier, err := selectByTier(ctx, s, authz.Deny(authz.ReasonGroupsSnapshotStale, "runs.drive", ""),
		func() (pick, types.CapabilitySubjectType, error) {
			d, g, tier, err := s.cfg.Store.ResolveUserDrive(ctx, users, nil, userType)
			return pick{d, g}, tier, err
		}, s.cfg.Store.HasGroupTierDriveGrants)
	switch {
	case errors.Is(err, errGroupsSnapshotStale):
		return nil, err
	case errors.Is(err, store.ErrNotFound):
		return nil, nil // no group tier could have been hiding one
	case err != nil:
		return nil, fmt.Errorf("api: resolve user drive: %w", err)
	}
	return newResolvedDrive(p.d, p.g, tier, users, ceiling)
}

// displayReadCtxKey marks a resolve made to DISPLAY a state, not to enforce one.
// The two groups_snapshot_stale deciding sites write an authz.denied row, and GET /me reaches BOTH on every console
// poll, so a member with an unanswerable group snapshot produced denial rows on a TIMER for a run nobody asked
// for. An audit row is the operator's count of who was refused, and page views are not refusals.
// It is set by the display callers, never by a middleware, so the default is "enforcing" and a new enforcement
// seam cannot inherit the suppression: seedRequestDrives, the launch and preflight paths and every other caller
// keep recording. The display callers are GET /me and POST /drives/preview (whose handler is "still not
// audited"; the row it wrote named the ADMIN asking as the refused principal). The DECISION is unchanged: /me
// still refuses to answer and still reports groups_snapshot_stale; only the operator-facing ROW is removed.
type displayReadCtxKey struct{}

func withDisplayRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, displayReadCtxKey{}, true)
}

func isDisplayRead(ctx context.Context) bool {
	v, _ := ctx.Value(displayReadCtxKey{}).(bool)
	return v
}

// resolveUserDriveFor is the store read plus the absent-row doctrine, shared by the enforcement path above and by
// the preview endpoint below so the two cannot answer differently for the same claims.
// Order matters, as in ceilingFromUnit: the REAL-ERROR check runs FIRST, ahead of the nil-row one, because a failed
// resolve also returns nil rows, and checking nil first would turn every store failure into "no grant matched" and
// mount nothing, the fail-quiet this file exists to refuse.
// The nil-store guard is repeated here because THIS is the door the preview handler enters through, and the ~30
// nil-store doubles in this package must not start panicking on it.
func (s *Server) resolveUserDriveFor(ctx context.Context, users, groups []string, userType string, ceiling driveSizeCeiling) (*types.ResolvedDrive, error) {
	if s.cfg.Store == nil {
		return nil, nil
	}
	d, g, tier, err := s.cfg.Store.ResolveUserDrive(ctx, users, groups, userType)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("api: resolve user drive: %w", err)
	}
	if err != nil {
		return nil, nil // ErrNotFound: no grant matched, so no drive
	}
	return newResolvedDrive(d, g, tier, users, ceiling)
}

// driveSizeCeiling is the TWO numbers that bound a resolved drive's size, folded at one site so launch, GET /me and
// POST /drives/preview cannot disagree about how big a drive is. Both are 0 = UNLIMITED, and kept apart until the
// fold because the warning has to say which one bit: the deployment caps every drive, or the assigned profile caps
// yours. DeploymentMiB is storage.user_drive.max_size_mib, re-applied HERE because a ceiling LOWERED after
// allocations exist binds nothing at the admin write boundary (userDriveWriteRefusal). ProfileMiB is
// GovernanceLimits.MaxDriveSizeMiB, PER PRINCIPAL, so it cannot be applied at a grant write: this resolver is the
// only scope holding both facts. A clamp, never a refusal: refusing would take a member's storage away over a
// number. It clamps a NUMBER; on `external` backends (a share, a static claim) that number binds no bytes at all,
// which is what the frozen honesty sentence says.
type driveSizeCeiling struct {
	DeploymentMiB int
	ProfileMiB    int
	// TeamDrives is storage.user_drive.team_drives, read in the same site-config
	// read: off, a team drive resolves per person.
	TeamDrives bool
}

// bound is the ONE expression both ceilings meet: the smaller of the two, with a
// zero standing for "no ceiling" rather than for "nothing allowed". It answers
// (0, "") when neither binds, and otherwise the bound and which half set it.
func (c driveSizeCeiling) bound() (int, string) {
	orUnlimited := func(v int) int {
		if v <= 0 {
			return math.MaxInt
		}
		return v
	}
	bound := min(orUnlimited(c.DeploymentMiB), orUnlimited(c.ProfileMiB))
	switch {
	case bound == math.MaxInt:
		return 0, ""
	case bound == c.ProfileMiB:
		// The profile wins a TIE, deliberately: the number is the same either
		// way, and the per-principal half is the one an admin can change for this
		// one member.
		return bound, driveBoundByUnit
	default:
		return bound, driveBoundByDeployment
	}
}

// The two values driveSizeCeiling.bound names, and the two the clamp's log line
// carries — an operator filtering on `bound_by` is asking which ceiling to edit.
const (
	driveBoundByUnit       = "governance_unit"
	driveBoundByDeployment = "deployment"
)

// driveSizeCeilingFor folds a principal's governance MaxDriveSizeMiB together with the deployment's own
// storage.user_drive.max_size_mib: the ONE read of the org half, so the three surfaces share a spelling.
// A site-config read that FAILS is an ERROR, never a zero: a ceiling that could not be read is not "no ceiling".
// The switch is answered HERE (errDrivesDisabled) because this is the one read every surface passes through: the
// block carries two facts, `disabled` and `max_size_mib`, and taking the number while dropping the switch is how
// /me and the preview came to offer an allocation the launch path refuses 422.
func (s *Server) driveSizeCeilingFor(ctx context.Context, profileMaxMiB int) (driveSizeCeiling, error) {
	provider, err := s.userDriveProvider(ctx)
	if err != nil {
		return driveSizeCeiling{}, fmt.Errorf("api: resolve user drive: %w", err)
	}
	if provider.Disabled {
		return driveSizeCeiling{}, errDrivesDisabled
	}
	return driveSizeCeiling{DeploymentMiB: provider.MaxSizeMiB, ProfileMiB: profileMaxMiB, TeamDrives: provider.TeamDrives}, nil
}

// newResolvedDrive folds one winning (drive, grant) pair into everything a runner or a preview needs. Four folds:
//   - A disabled winner is paused and returns before anything is derived: a paused drive mounts nothing, and
//     deriving a home anyway can FAIL (DriveHomeName) and answer a paused member with the wrong 422.
//   - HOME OVERRIDE applies on the user tier only. types.ValidateUserDriveGrant refuses to store one on a group or
//     all row; the gate is repeated because an older binary's row would hand a whole group ONE directory.
//   - SIZE is the grant's override when set, else the drive's (0 = unset on both), then CLAMPED to the deployment's
//     and this principal's ceilings (driveSizeCeiling), per RESOLVED drive.
//   - WRITABLE is the override when present, else the drive's: a COALESCE, not an intersection. The RUN REQUEST
//     may only narrow it, never widen it, one layer up.
//
// A home that cannot be derived is errDriveUnmountable (422), never a guess: a fabricated segment either collides
// with another member's home or escapes it.
func newResolvedDrive(d *types.UserDrive, g *types.UserDriveGrant,
	tier types.CapabilitySubjectType, users []string, ceiling driveSizeCeiling) (*types.ResolvedDrive, error) {
	// A store answering (nil, nil, "", nil) means the absent-row doctrine
	// rather than a dereference, so no caller has to have checked on its
	// behalf — the same guard ceilingFromUnit keeps for a nil profile.
	if d == nil || g == nil {
		return nil, nil
	}
	size := d.SizeMiB
	if g.SizeMiBOverride > 0 {
		size = g.SizeMiBOverride
	}
	// One line, naming which ceiling bit: the member's number is bounded, and the
	// operator's log says which of the two to edit. Not an audit row — nobody was
	// denied anything (composer.Clamp's own doctrine for the sibling ephemeral
	// cap), and not a refusal, for the reason driveSizeCeiling states.
	if bound, by := ceiling.bound(); bound > 0 && size > bound {
		slog.Warn("wardynd: user drive: a drive's size was clamped to a ceiling",
			slog.String("drive", d.Name), slog.Int("allocated_mib", size),
			slog.Int("ceiling_mib", bound), slog.String("bound_by", by))
		size = bound
	}
	writable := d.Writable
	if g.WritableOverride != nil {
		writable = *g.WritableOverride
	}
	team := d.Team && ceiling.TeamDrives
	if team {
		// A team allocation is read-only unless the admin ticked "members can write",
		// and never writable on a drive that is itself read-only, whatever the
		// allocation's writable override says.
		writable = writable && g.MembersCanWrite && d.Writable
	}
	resolved := &types.ResolvedDrive{
		Drive: *d, Grant: *g, Tier: tier,
		SizeMiB:     size,
		Writable:    writable,
		Enforcement: types.EnforcementFor(d.Backend),
		Team:        team,
	}
	// The size and mode folds run for a paused row too: what the member is
	// shown is the allocation that is off, and reading the drive's own size
	// where the grant overrode it would name a different one.
	if !g.Enabled {
		resolved.Paused = true
		return resolved, nil
	}
	if team && tier == types.DriveSubjectPortal {
		return portalResolvedDrive(resolved)
	}
	if team {
		return teamResolvedDrive(resolved, tier)
	}
	if tier == types.DriveSubjectPortal {
		// With team drives off a portal's drive is never a per-person folder: it mounts nothing.
		return nil, fmt.Errorf("%w: %s", errDriveUnmountable, driveTeamOffMsg)
	}
	// The managed non-hash refusal, repeated for a row written by an older binary or by hand. A managed object is
	// named by the HOME alone, and neither non-hash template can name one safely: under `email_local` two principals
	// sharing the part before "@" resolve to ONE volume or PVC; under `sub` the name is unique but publishes the
	// sign-in subject in an object name `docker volume ls` and `kubectl get pvc` print. EVERY non-hash template is
	// refused (types.ManagedBackendRejectsTemplate, the write boundary's own rule). It runs BEFORE the derivation:
	// the home it would derive is the colliding one. The member sentence names the sign-in IDENTITY the home is
	// derived from, not the email claim, since on a `sub` row the email had no part in it.
	if types.ManagedBackendRejectsTemplate(d.Backend, d.HomeTemplate) {
		slog.Warn("wardynd: user drive: a managed drive carries a non-hash home template, which cannot safely name one object per person",
			slog.String("drive", d.Name), slog.String("backend", string(d.Backend)),
			slog.String("home_template", string(d.HomeTemplate)))
		// REFUSED_BACKEND's frozen shape, whose parenthesised half is where the
		// admin's diagnosis goes — the same reuse driveShareIsBindable makes for
		// the roots ceiling, and the same honest reading: from the member's side
		// "the roots moved" and "this row could not be authored today" are one
		// fact, which is that this deployment cannot mount their drive.
		return nil, fmt.Errorf("%w: drive: this deployment cannot mount your drive "+
			"(its directory name is derived from your sign-in identity, which cannot safely name one %s object per person — "+
			"ask an admin to change how this drive names directories)", errDriveUnmountable, d.Backend)
	}
	// The mirror refusal, repeated for the same class of row: a share's directories are named by whoever owns the
	// share and Wardyn never mkdir's on one, so a `hash` home names a directory that cannot exist. A row that
	// PREDATES the write boundary's rule would resolve and then meet the MISSING-HOME refusal, which asks an admin to
	// create a directory named after a digest; the right remedy is the template. It runs BEFORE the derivation, like
	// the managed arm. The share rule keys on who NAMES the object (types.DriveObjectNamedByWardyn): host_path
	// refuses `hash`, and k8s_pvc_static (a share Wardyn names) refuses `email_local` instead.
	if types.ShareBackendRejectsTemplate(d.Backend, d.HomeTemplate) {
		slog.Warn("wardynd: user drive: a share drive is templated on a hash, which names a directory nobody created",
			slog.String("drive", d.Name), slog.String("backend", string(d.Backend)),
			slog.String("home_template", string(d.HomeTemplate)))
		// REFUSED_BACKEND's frozen shape again, whose parenthesised half is
		// where the admin's diagnosis goes — the same reuse the managed arm and
		// driveShareIsBindable both make, and the same honest reading: from the
		// member's side this deployment cannot mount their drive.
		return nil, fmt.Errorf("%w: drive: this deployment cannot mount your drive "+
			"(its directory name comes from a hash, and a share's directories are named by whoever owns the share — "+
			"ask an admin to change how this drive names directories)", errDriveUnmountable)
	}
	override := ""
	if tier == types.CapabilitySubjectUser {
		override = g.HomeOverride
	}
	subject := driveHomeSubject(d.HomeTemplate, users)
	// An admin's override names the home without the subject; a derived home needs a subject that
	// cannot fold onto another one.
	if strings.TrimSpace(override) == "" && types.DriveSubjectFoldsOntoASCII(d.HomeTemplate, subject) {
		slog.Warn("wardynd: user drive: no home is derived from this principal's subject; a home override names one",
			slog.String("drive", d.Name), slog.String("home_template", string(d.HomeTemplate)))
		return nil, fmt.Errorf("%w: %s", errDriveSubjectUnsupported, driveSubjectUnsupportedMsg)
	}
	home, err := types.DriveHomeName(*d, subject, override)
	if err != nil {
		// The BODY is the frozen member sentence and NOTHING ELSE: types.DriveHomeName's own message names a template and
		// a regex, an operator's diagnostic that reads to a member as gibberish. It goes to the LOG, where the operator
		// already looks, and the member's 422 stays byte-identical to the mock. DriveHomeName SHORT-CIRCUITS on the
		// override, so home_override_set true means the invalid value is the ADMIN's stored one and the template had no
		// part in it; without the field the diagnostic named home_template for a failure the template did not cause.
		// The flag, never the value: a directory name is often a person's username.
		slog.Warn("wardynd: user drive: a home name could not be derived for this principal",
			slog.String("drive", d.Name), slog.String("backend", string(d.Backend)),
			slog.String("home_template", string(d.HomeTemplate)),
			slog.Bool("home_override_set", strings.TrimSpace(override) != ""),
			slog.String("failure", driveHomeFailureClass(*d, subject, override)))
		// Filed, not fixed here: the sentence blames the member for an admin's value (when an override is set it is the
		// only thing that can have failed, yet d.HomeTemplate is interpolated unconditionally). It is not fixed here
		// because the member-copy table is declared COMPLETE and no row covers "an administrator's setting for your drive
		// is invalid"; that is new member copy, filed for the owner's canon sitting.
		// The FROZEN sentence goes first, byte-for-byte, then the substrate's own clause when the substrate is stricter
		// than the sentence describes: the canon describes driveHomeSegmentRe (the DOCKER rule), while a k8s backend
		// enforces driveHomeSegmentK8sRe, which also forbids `_` and a trailing `-`/`.` (an Entra `sub` is base64url and
		// carries `_`). The canon is not reworded; types.DriveHomeStricterRuleClause is APPENDED, the server-composed class.
		return nil, fmt.Errorf("%w: %s", errDriveUnmountable,
			strings.TrimSpace(fmt.Sprintf("drive: your %s cannot name a directory "+
				"(lowercase letters and digits, then . _ -, up to 63 characters) — "+
				"ask an admin to set your directory name %s",
				d.HomeTemplate, types.DriveHomeStricterRuleClause(d.Backend))))
	}
	resolved.HomeName = home
	resolved.ObjectName = types.DriveObjectName(*d, home)
	// The fingerprint of the principal the home was derived FROM, which the home
	// cannot answer for once a template or an override has folded two subjects
	// onto one segment. Derived from the SAME subject DriveHomeName was handed —
	// never from users[0] again — so the label the driver stamps and the object
	// it stamps it on were decided by one claim.
	resolved.SubjectHash = types.DriveSubjectHash(subject)
	return resolved, nil
}

// teamResolvedDrive finishes a team drive's resolution: ONE folder derived from
// the drive (types.DriveTeamHome), the same for every member, and no subject
// fingerprint, since the object is nobody's own. Only a group allocation
// reaches it: the write boundary refuses any other (types.ValidateTeamDriveGrant),
// and a row written around it mounts nothing.
func teamResolvedDrive(resolved *types.ResolvedDrive, tier types.CapabilitySubjectType) (*types.ResolvedDrive, error) {
	if err := types.ValidateTeamDriveGrant(resolved.Drive, types.UserDriveGrant{SubjectType: tier, HomeOverride: resolved.Grant.HomeOverride}); err != nil {
		slog.Warn("wardynd: user drive: a team drive's allocation breaks the team rule and mounts nothing",
			slog.String("drive", resolved.Drive.Name), slog.String("tier", string(tier)))
		return nil, fmt.Errorf("%w: drive: this deployment cannot mount drive %s (a team drive is allocated to groups or eligible issuer portals; ask an admin)",
			errDriveUnmountable, resolved.Drive.Name)
	}
	resolved.HomeName = types.DriveTeamHome(resolved.Drive)
	resolved.ObjectName = types.DriveObjectName(resolved.Drive, resolved.HomeName)
	return resolved, nil
}

// driveHomeFailureClass names why types.DriveHomeName refused, without the
// error text, which embeds the subject, the derived name or the override.
func driveHomeFailureClass(d types.UserDrive, subject, override string) string {
	switch {
	case strings.TrimSpace(override) != "":
		return "override_invalid"
	case strings.TrimSpace(subject) == "":
		return "no_subject"
	case d.HomeTemplate != types.HomeTemplateHash && d.HomeTemplate != "" && !d.HomeTemplate.Valid():
		return "unknown_template"
	case d.HomeTemplate == types.HomeTemplateEmailLocal && !strings.Contains(subject, "@"):
		return "no_email_claim"
	}
	return "derived_invalid"
}

// driveHomeSubject picks WHICH of the caller's identities the drive's home template names: the one selection
// types.DriveHomeName cannot make, because by then the claims are a flat list with no labels.
// It is POSITIONAL, and that is the contract: capabilitySubjects builds the list as [lowercased sub, email] and
// both entrances to this resolver preserve that order, so the LAST entry is the email whenever the caller
// presented both and the first is their stable primary identity. Deliberately not a shape guess ("an @ makes it
// an email"): a second opinion about which claim is which is how two surfaces start disagreeing about one person.
// A caller who presented only a sub and a drive templated on `email_local` gets a refusal naming the remedy (a
// home override on their grant), not a guess.
func driveHomeSubject(tmpl types.HomeTemplate, users []string) string {
	if len(users) == 0 {
		return ""
	}
	switch tmpl {
	case types.HomeTemplateEmailLocal:
		return users[len(users)-1]
	default:
		return users[0]
	}
}
