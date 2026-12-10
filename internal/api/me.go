// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// handleMe reports the authenticated principal, how they authenticated, their
// session-derived role, their session email, and whether they hold the admin role,
// so the UI can show the real signed-in user instead of a placeholder AND hide
// the admin-only actions instead of letting a member discover them as raw
// 403s. It sits behind humanOrAdminAuth, so reaching it already proves
// authentication.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	method := "token"
	switch {
	case s.cfg.LocalMode:
		method = "local"
	case oidc.PrincipalFromContext(r.Context()) != "":
		method = "sso"
	}
	principal := principalFromRequest(r)
	// The REAL session role, not a two-valued re-derivation of it: the tier
	// set is three-valued (admin / security_admin / member) and
	// collapsing it through isOperator here would report a security admin as a
	// plain member — the console's own account chip, and every consumer of this
	// field, would then contradict what the server actually enforces.
	//
	// oidc.RoleAdmin is the fallback for a caller with NO verified OIDC human
	// (admin token, local mode, OIDC unconfigured), which is byte-identical to
	// what this endpoint returned before: those callers have no session role,
	// and isOperator's own no-human arm already calls them admins.
	role := oidcRoleFromContext(r.Context())
	if oidcHumanFromContext(r.Context()) == "" {
		role = oidc.RoleAdmin
	}
	body := map[string]any{
		"principal": principal,
		"method":    method,
		"role":      role,
		"email":     oidcEmailFromContext(r.Context()),
		// The IdP's display name, "" outside SSO or when the IdP sent none. The
		// console header reads name, then email, then principal — the principal
		// (the sub) stays the key every ownership check compares against.
		"name": oidcNameFromContext(r.Context()),
		// The SAME predicate operatorOnly gates every admin route with
		// (isOperator, http.go) — never a second, driftable copy of the rule.
		// Kept for the console, which already consumes it: operator == role==admin.
		//
		// DELIBERATELY NOT widened to include security_admin. Its ~20 UI
		// consumers gate SUPER-admin writes (secrets, LLM credential, setup,
		// workspace writes); widening it here would hand a security admin
		// controls the server then refuses, which is the raw-403 discovery this
		// field exists to prevent. security_operator below is the additive
		// answer for the surfaces that DO move.
		"operator": s.isOperator(r.Context()),
		// The SAME predicate the securityOps group gates the security
		// governance routes with (isSecurityOperator, http.go) — the same
		// never-a-second-copy rule as "operator" directly above. True for an
		// admin too: the tiers overlap on this surface.
		"security_operator": s.isSecurityOperator(r.Context()),
		// The user view (renamed in 0.8 from "view as member"/member_mode —
		// docs/OPERATIONS.md's "Renamed in 0.8" appendix): this admin has
		// asked to be treated as a user for the rest of the session, so the
		// console can say so in a persistent banner. Every field ABOVE is
		// already clamped — role reads "user", both predicates read false —
		// which is the point: the console needs no second rule, it needs to
		// know the state it is in so the way OUT is always on screen.
		//
		// false for a real user and for every non-SSO caller, so an older
		// client reading an absent key and a newer one reading false agree.
		"user_view": oidc.MemberModeFromContext(r.Context()),
		// WHICH POSTURE of that view: the no-credential
		// preview, in which this caller's own per-user model credential reads as
		// absent. It implies user_view above, so the console reads it only to
		// choose which banner sentence to paint — the ceilings differ, and the
		// one nobody may misread is that sign-in is refused until they exit.
		"user_view_no_credential": oidc.MemberPreviewNoCredential(r.Context()),
		// Whether the preview is worth offering on this deployment: the posture
		// hides something only where the model-access agent's roster row is
		// per_user, so on a `shared` install the console must not offer an entry
		// whose banner would assert a state the deployment contradicts. The server
		// also refuses to GRANT it there (handleSetUserView) as defence in depth.
		//
		// ANDed with the two admin tiers (a user has nothing to pause); the console
		// still applies the "SSO session" half of the rule.
		//
		// The tiers are the left operand on purpose: they are context reads and
		// userPreviewApplies is a GetSiteConfig, so the config is read only for the
		// tier the key exists for, not on every caller of the most-polled route.
		"user_preview_available": (s.isOperator(r.Context()) || s.isSecurityOperator(r.Context())) &&
			s.userPreviewApplies(r.Context()),
	}
	// #1335: whether the person inside the user view is STAMPED a super admin
	// (admin, not security_admin) — the one bit the console needs to decide if it
	// may offer the link to the admin-only recap, which every clamped field above
	// cannot answer. Present only while the view is on for a stamped admin or
	// security_admin (true only for the former); absent for a real user, the
	// admin token, local mode and outside the view. Advisory UI data only: the
	// server's own gates read the clamped role, never this.
	if superAdmin, ok := s.meUserViewSuperAdmin(r); ok {
		body["user_view_super_admin"] = superAdmin
	}
	body["user_type"] = s.meUserType(r)
	// The type whose deletion turned the user view off, until the next
	// switch: the console says why it is back in the Admin view.
	body["user_view_dropped"] = meUserViewDropped(r.Context())
	// #912: the type the switch's dropdown preselects before the view is
	// entered — "" when there is nothing to preselect (already in the view,
	// or no human identity to remember a choice for).
	body["user_view_preselect_type"] = s.meUserViewPreselectType(r)
	// #912, H2: the org's user types, present only for a STAMPED admin or
	// security_admin (never a real member) — this is what lets the type
	// picker work from INSIDE the view too, where the effective role is
	// clamped to user and GET /user-types (securityOps) would 403 it.
	body["user_view_types"] = s.meUserViewTypes(r)
	// The AddWorkspaceDialog root-constraint hint: null for an operator (the
	// dialog never renders it) and for a member with no configured root either way
	// (RootsFor's empty-means-unavailable contract). Presentational only:
	// ValidateUserMountSource, not this value, enforces the boundary at bind time.
	//
	// Keyed on !isOperator, NOT on role == RoleUser: the constraint follows the
	// workspace-OWNERSHIP namespace (secretOwnerFromRequest, deliberately still
	// isOperator, see runs_policy.go), so a SECURITY ADMIN's workspaces are
	// owner-stamped like a member's and clamped by the same roots. Byte-identical
	// for the two pre-0.7 tiers; without it the third tier would be clamped at
	// bind time with no hint shown.
	body["member_local_dir_root"] = nil
	if !s.isOperator(r.Context()) {
		body["member_local_dir_root"] = memberLocalDirRootLabel(s.cfg.UserMounts.RootsFor(principal))
	}
	// The caller's USER DRIVE (migration 0054), nil-means-none like
	// member_local_dir_root above, so "you have none" needs no sentinel.
	// NOT keyed on !isOperator, unlike the root hint above: a workspace root
	// bounds a MEMBER's authoring, while a drive is allocated to a PRINCIPAL. A
	// security admin's or SSO admin's drive resolves like a member's. An operator
	// with no per-human identity (admin token, local mode) still gets nil, because
	// the resolver refuses to name a home for a caller with no subject, not
	// because of their tier.
	//
	// A nil *meUserDrive stored in an `any` is a typed nil that encoding/json
	// renders as null; assigned through the typed local so that holds by
	// construction.
	body["user_drive"] = nil
	ud, unavailable := s.resolveMeUserDrive(r)
	if ud != nil {
		body["user_drive"] = ud
	}
	// The DOOR, as a SIBLING of the allocation rather than a field inside it
	// (owner ruling at the mock gate): the profile name when this caller's
	// governance profile denies mounting a drive, "" when it does not.
	//
	// Two keys because there are FOUR states and one key can only carry three.
	// A member with no allocation and a shut door is a real state, and it is the
	// one where the obvious advice — "ask an admin for an allocation" — is
	// wrong. Always PRESENT (never omitted), so an older daemon's missing key is
	// distinguishable from an open door.
	deniedBy, doorReason := s.userDriveDeniedByUnit(r)
	body["user_drive_denied_by_unit"] = deniedBy
	// A ceiling that could not be resolved makes the DOOR unknown, not open, and
	// an unknown door must not ship beside an allocation the card would then
	// offer: the checkbox and its writable/read-only sentence would promise a
	// mount the create path refuses at that same ceiling. So the allocation is
	// suppressed with it and the reason says which half is missing — the caller
	// is told "I cannot answer", never "yes" to a question nobody answered.
	if doorReason != "" {
		body["user_drive"] = nil
		// The widening yields to a different remedy, and only to that: a TRUNCATED
		// group snapshot fails BOTH resolves (the drive resolver names
		// groups_snapshot_stale, the token the launch path's 403 carries). Overwriting with the generic token would tell
		// the member "governance is unavailable" (wait, or ask an operator) while
		// POST /runs says "sign in again (or re-mint your API token)"; only the
		// latter is theirs to act on. Scoped to that token, not "any narrower
		// reason": `unavailable` and `governance_unavailable` both mean wait, so
		// preferring one tells the member nothing new.
		// The SUPPRESSION above stays unconditional: an unknown door never ships
		// beside an allocation. The token can come from either half
		// (userDriveDeniedByUnit returns the reason), and the unknown user type
		// survives the same way: its remedy is not "wait for an operator".
		switch {
		case unavailable == driveUnavailableGroups || doorReason == driveUnavailableGroups:
			unavailable = driveUnavailableGroups
		case unavailable == driveUnavailableUserType || doorReason == driveUnavailableUserType:
			unavailable = driveUnavailableUserType
		default:
			unavailable = driveUnavailableGovernance
		}
	}
	// The third key, and why there are three rather than two. `user_drive: null`
	// means "you have no allocation", which is ADVICE ("ask an admin for one"),
	// and it was also what a member got when their group snapshot was stale, their
	// allocation could not name a directory, or the store was down: states whose
	// remedies differ, wearing the answer whose remedy is wrong for all of them.
	//
	// Always present, so an older daemon's missing key is distinguishable from a
	// daemon that answered "nothing is wrong". "" is that answer; every other value
	// is a token from the closed set beside writeDriveError, which composes the
	// sentence a member meets if they launch anyway.
	body["user_drive_unavailable"] = unavailable
	// The units this caller administers by a unit-admin grant (governance_unit_admin.go), so the console
	// can show them the Governance screens. Always present: [] for none.
	body["unit_admin_of"] = s.meUnitAdminOf(r)
	// Who to ask for a change to the policy that bounds this caller (deny-f2):
	// the leaf profile's published contact, the bare deployment arm, or null for
	// an operator and for any ceiling that could not be resolved. Always present.
	body["governance_contact"] = nil
	if ref := s.meGovernanceContact(r); ref != nil {
		body["governance_contact"] = ref
	}
	// A service identity's reach (me_service_reach.go); a person's body never carries the key.
	if _, _, ok := serviceIdentityFromContext(r.Context()); ok {
		reach, err := s.meServiceReach(r)
		if err != nil {
			writeServiceReachError(w, r, err)
			return
		}
		body["service"] = reach
	}
	// An SSO session dies outright at this instant (no refresh) — the
	// console polls this and warns ahead of it, rather than the human learning
	// about it from a sudden 401 that wipes mid-work state back to the gate.
	// Omitted (zero) for local/token auth, which has no session to expire.
	if exp := oidcExpiryFromContext(r.Context()); !exp.IsZero() {
		body["session_expires_at"] = exp.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, body)
}

// memberLocalDirRootLabel renders the operator's configured member root(s) as
// the short human-readable prose the dialog shows before a path is typed —
// never a dump of every prefix (ui-batch2-mock.md's M3 wire note). No "under "
// prefix: the UI's ROOT_HINT template (permissions-copy.ts) already supplies
// that word, so this returns the bare root(s) to avoid doubling it in the
// composed sentence. nil when roots is empty, the same "unavailable" signal
// RootsFor already uses.
func memberLocalDirRootLabel(roots []string) *string {
	if len(roots) == 0 {
		return nil
	}
	label := strings.Join(roots, " or ")
	return &label
}

// meUserType is /me's user_type: the type stamped on this SSO session at
// sign-in, or on this API token at mint or its holder's last sign-in, with its
// display name and description. nil for a caller with no type — the admin
// token and local mode. A type the store no longer holds, or a failed read,
// still names the id with an empty name/description: this is a label, and the
// controls that bind a type decide for themselves what a missing one means.
// Description rides here (UT-7a) so the user's own Getting Started page can
// introduce the type it names without a second round trip.
func (s *Server) meUserType(r *http.Request) *meUserTypeView {
	id := oidcUserTypeFromContext(r.Context())
	if id == "" {
		return nil
	}
	v := &meUserTypeView{ID: id}
	if s.cfg.Store == nil {
		return v
	}
	if t, err := s.cfg.Store.GetUserType(r.Context(), id); err == nil {
		v.Name = t.Name
		v.Description = t.Description
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.WarnContext(r.Context(), "api: could not read the caller's user type for /me", "user_type", id, "error", err)
	}
	return v
}

// meUserViewSuperAdmin says whether the role stamped on the caller's verified
// session is admin (true) or security_admin (false) while the user view is on;
// ok is false for everyone else. The context gates come first so the cookie is
// decoded only for a human in the view.
func (s *Server) meUserViewSuperAdmin(r *http.Request) (superAdmin, ok bool) {
	ctx := r.Context()
	if s.cfg.OIDC == nil || s.cfg.LocalMode || oidcHumanFromContext(ctx) == "" || !oidc.MemberModeFromContext(ctx) {
		return false, false
	}
	return s.cfg.OIDC.UserViewSuperAdmin(r)
}

type meUserTypeView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}
