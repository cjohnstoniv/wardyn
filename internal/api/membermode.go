// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// membermode.go — the two mint-door refusal sentences the user view carries, and the
// "view as a NEW user (not signed in)" preview, the second posture of the user view.
// Renamed in 0.8 from "view as member" / POST /me/member-mode
// (docs/OPERATIONS.md's "Renamed in 0.8" appendix; history not rewritten — a
// pre-0.8 audit row still reads auth.member_mode). handleSetUserView itself —
// the route this file used to serve — lives in user_view.go, which grew a
// chosen user type (#835/UT-13) before this rename sweep (#617) reached it;
// the authz.denied marker moved with it, into internal/authz.Datum.
//
// What the view is. An admin asks to be treated as a user for the rest of
// this browser session. internal/auth/oidc does the whole of the clamping:
// Session.MemberMode rides the existing cookie and contextWithPrincipal — the
// one read of the stamped role — publishes RoleUser instead. Nothing in this
// package re-derives a tier, so every predicate here (isOperator,
// isSecurityOperator, every ownsRunOrAdmin) follows for free.
//
// What it is not. It is not impersonation and it is not a second identity: the
// sub, email, groups, ownership and every audit row stay the admin's own. It is
// also not proof that a USER would be refused — a real second identity is that
// proof (docs/OPERATIONS.md names both, and the view's three ceilings).

import (
	"context"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// userViewNoHumanRefusal is the 400 for the no-per-human-role lane: the
	// admin token, local mode, and a deployment with no IdP configured at all.
	// All three are ONE shared credential that isOperator answers true for with
	// no session role to demote — so there is genuinely nothing to pause, and
	// pretending otherwise would ship the exact contradiction: a console that
	// says "you are a user" over an API that still says admin.
	userViewNoHumanRefusal = "The user view needs a signed-in SSO human: the admin token, local mode " +
		"and a deployment with no identity provider all use one shared credential with no per-person " +
		"role to pause. Sign in through SSO to use it."
	// userViewMintRefusal is the 409 the API-token mint door answers with
	// while the view is on: a token minted here would be re-stamped with the
	// caller's REAL role at their next sign-in (store.RefreshAPITokenIdentity,
	// fired by OnLogin), so a "user" token would quietly become an admin one
	// and outlive the view that created it. The SSH-key door no longer refuses:
	// a key registered in the view is stored capped instead (sshkeys.go,
	// migration 0070).
	userViewMintRefusal = "To mint a token, switch to Admin view: use the Console view switch beside the Wardyn logo, or at the top of the menu on a narrow screen."
)

// The S1 launch refusal (M-8): a run is a user act, so a browser session in
// the Admin view does not start one. Shares its reason, authz.ReasonAdminView,
// with userViewGate's own launch answer for a deleted user-view type
// (user_view.go); that one route through authz.Deny is what
// TestNoAdHocAuthz (G4) requires of a registered reason.
const adminViewLaunchRefusal = "Runs start in the user view. Use User view at the top of the console to start one."

// refuseAdminViewLaunch answers create, preflight and policy-preview with a 409
// when the caller is an SSO browser session in the Admin view, and reports
// whether it did. The User view needs no test of its own: contextWithPrincipal
// clamps its role to member, so isSecurityOperator is already false there.
//
// The CLI, CI and every bearer are untouched: the admin token and local mode
// publish no OIDC human, and a wdn_ token carries its token id. A request that
// carries both a session cookie and a bearer takes the cookie lane
// (humanOrAdminAuth) and is refused here, the fail-closed direction.
//
// Written directly rather than through s.refuse: like userViewGate's own
// launch answer, ReasonAdminView is registered with no Audit (its cause,
// when there is one, is audited under its own reason), and the body's
// `reason` is part of the pinned wire contract (assertAdminViewRefusal),
// which s.refuse does not put on the wire.
func (s *Server) refuseAdminViewLaunch(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	if oidcHumanFromContext(ctx) == "" || apiTokenIDFromContext(ctx) != uuid.Nil || !s.isSecurityOperator(ctx) {
		return false
	}
	d := authz.Deny(authz.ReasonAdminView, r.URL.Path, adminViewLaunchRefusal)
	writeJSON(w, d.Status, errorBody{Error: d.Sentence, Reason: string(d.Reason)})
	return true
}

// previewHidesOwnCredential reports whether THIS request is being made inside
// the no-credential preview, in which the caller's own per-user model
// credential must read as absent.
//
// Why the read chokepoints and not the scope. readAWSSSOBlob and ownSecret are
// the places a person's own model credential is read, so one guard at each
// makes every downstream state — /setup/status's provider_access, the create
// door's liveness check, dispatch — answer "not connected" with no rule of
// their own. Every one of them already fails closed on an absent credential;
// the preview simply reaches that arm.
//
// Not a widening in any direction. It can only make a read answer ABSENT, and
// absent is the fail-closed answer everywhere it lands. The writers never
// consult it, and a provider's sign-in door refuses inside it, since a capture
// would land on the admin's own identity.
//
// It is a request-scoped fact. It rides the context published by
// oidc.contextWithPrincipal, so it is visible exactly as long as the request's
// context is: every dispatch this reaches today is handler-synchronous and
// detaches with context.WithoutCancel, which preserves values. A future
// DEFERRED dispatcher — one that re-creates a context from the run row rather
// than carrying the caller's — would stop seeing it, and would then resolve the
// admin's REAL credential for a run created inside the preview. Nothing is
// stored on the run to prevent that, deliberately (the preview is a view, not a
// run attribute); a deferred dispatcher must therefore refuse or re-derive it,
// not inherit it silently.
func previewHidesOwnCredential(ctx context.Context) bool {
	return oidc.MemberPreviewNoCredential(ctx)
}

// userPreviewApplies reports whether the no-credential posture would MEAN
// anything on this deployment: a model provider has to be on, since every model
// credential is each person's own and there is otherwise nothing a new user
// would be missing.
//
// It is the AVAILABILITY rule, enforced at the write (the toggle) and published
// on /me, rather than left to the console. FAIL-CLOSED on a site config that
// could not be read: false downgrades to the plain mode rather than promising a
// hiding that will not happen.
func (s *Server) userPreviewApplies(ctx context.Context) bool {
	sc, ok := s.siteConfigSnapshot(ctx)
	return ok && slices.ContainsFunc(modelProviderRows(sc), func(p types.ModelProvider) bool { return !p.Disabled })
}
