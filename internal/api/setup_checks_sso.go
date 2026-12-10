// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

// setup_checks_sso.go holds the two OIDC-role-derivation /setup/status rows —
// split out of setup_checks.go (#491) to keep it under the file-size gate.

// ssoRBACCheck warns when OIDC is configured and either of two conditions makes some signed-in human derive role "admin"
// by accident rather than by name (internal/auth/oidc's deriveRole; accessRolePosture's `before` reads the same arm).
// (1) Nothing splits admins from members: no role mapping (chart WARDYN_OIDC_ROLE_MAP or a console-managed row, migration
// 0051) and no admin list (WARDYN_OIDC_OPERATOR_EMAILS). Fine for one operator, but it silently grants admin to EVERY
// signed-in human once a second appears. An admin list alone is ok: an unmatched person derives user. This arm wins over
// the second, so one banner shows. (2) A role map IS set but WARDYN_OIDC_DEFAULT_ROLE=admin (defaultRoleAdmin), so every
// sign-in the map misses falls through to admin (deriveRole's arm 3). Cause "default_role" picks the sentence
// (everyone-admin-banner.tsx); Blocking is this row's own concern, so arm 2 blocks the console like arm 1. An admin list
// ALONE does not trip it: deriveRole reads defaultRole only when the merged role map is non-empty.
//
// consoleRows is whether the store holds a People-step row (a nil Store reads false, the conservative direction: it
// surfaces the warning). Only surfaced when OIDC is configured. Wording per docs/design/admin-access-canon.md (frozen).
func ssoRBACCheck(oidcConfigured, roleMapConfigured, consoleRows, adminList, defaultRoleAdmin bool) (SetupCheck, bool) {
	if !oidcConfigured {
		return SetupCheck{}, false
	}
	detail, fix, cause, warn := ssoRBACWarnReason(roleMapConfigured, consoleRows, adminList, defaultRoleAdmin)
	if !warn {
		return SetupCheck{
			ID: "sso_rbac", Label: "Who is an admin", Status: "ok",
			Detail: "People are mapped to admin or user, so a person's role comes from their sign-in.",
		}, true
	}
	// The one Blocking: true site for this row (setup_blocking_guard_test.go
	// parses the AST per function, not per branch) — shared by both warn causes.
	return SetupCheck{
		ID: "sso_rbac", Label: "Who is an admin", Status: "warn",
		Detail: detail, Fix: fix, Cause: cause,
		Blocking: true,
	}, true
}

// ssoRBACWarnReason picks which of the two sso_rbac warn causes applies, or
// reports no warning at all. Arm 1 (neither role map, console rows, nor admin
// list) takes priority over arm 2 (a role map or console rows set, AND
// defaultRoleAdmin) per Q491-1: a deployment with neither set reads #484's
// original sentence even if the default role is also admin, so the packet
// shows one banner, never two competing ones. Arm 2 requires an actual role
// map (roleMapConfigured || consoleRows) — an admin list alone does not
// trip it, because deriveRole ignores defaultRole when the merged map is
// empty, so an unmatched person there derives user regardless.
func ssoRBACWarnReason(roleMapConfigured, consoleRows, adminList, defaultRoleAdmin bool) (detail, fix, cause string, warn bool) {
	switch {
	case !roleMapConfigured && !consoleRows && !adminList:
		return "Nobody is mapped to a role and no admin list is set, so everyone who signs in is an admin.",
			"Map people to admin or user on the People step, so only the people you name can change this deployment.",
			"", true
	case defaultRoleAdmin && (roleMapConfigured || consoleRows):
		return "A role map is set, but the default role is admin, so a sign-in the map doesn't match is still an admin.",
			"Set WARDYN_OIDC_DEFAULT_ROLE to user or a user type (chart: env.WARDYN_OIDC_DEFAULT_ROLE), so a sign-in the role map doesn't match becomes a user, not an admin.",
			"default_role", true
	default:
		return "", "", "", false
	}
}

// tlsCookiePostureCheck warns when the OIDC redirect URL is https — evidence
// that TLS terminates somewhere in front of this deployment — but wardynd
// still computed secureCookies=false (validateConfig, cmd/wardynd/main.go: the
// exact condition this inverts is tlsEnabled||WARDYN_TLS_TERMINATED), so the
// session cookie is issued without the Secure attribute: the classic
// behind-an-ingress misconfiguration where WARDYN_TLS_TERMINATED was never
// set. Only surfaced when OIDC is configured AND the redirect URL is https —
// there is nothing to warn about otherwise.
func tlsCookiePostureCheck(oidcConfigured bool, redirectURL string, secureCookies bool) (SetupCheck, bool) {
	if !oidcConfigured || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(redirectURL)), "https://") {
		return SetupCheck{}, false
	}
	if secureCookies {
		return SetupCheck{
			ID: "tls_cookie_posture", Label: "TLS/cookie posture", Status: "ok",
			Detail: "The OIDC redirect URL is https and wardynd knows the connection is TLS-protected; session cookies are marked Secure.",
		}, true
	}
	return SetupCheck{
		ID: "tls_cookie_posture", Label: "TLS/cookie posture", Status: "warn",
		Detail: "The OIDC redirect URL is https but WARDYN_TLS_TERMINATED is not set, so wardynd still thinks it is serving plain HTTP: the session cookie is issued WITHOUT the Secure attribute.",
		Fix:    "Set WARDYN_TLS_TERMINATED=true (helm: env.WARDYN_TLS_TERMINATED) when TLS terminates at an upstream reverse proxy/ingress.",
	}, true
}

// ssoDiscoveryCheck is the /setup/status row for an identity provider this server has not reached since it
// started. It warns while the authenticator is pending (sign-in is closed and logouts are held), and after
// discovery when any held logout was not applied for a reason the person at the provider must be checked for:
// it failed verification, the queue was full, or the route was rate limited. A logout refused as malformed or
// as a reserved principal is refused by a discovered server too, so it does not count. Never Blocking.
func ssoDiscoveryCheck(pending bool, st oidc.LogoutQueueStats) (SetupCheck, bool) {
	lost := st.Unverifiable + st.RefusedQueueFull + st.RateLimited
	switch {
	case pending:
		return SetupCheck{
			ID: "sso_discovery", Label: "Identity provider", Status: "warn",
			Detail: fmt.Sprintf("This server has not reached the identity provider since it started: sign-in is closed, and %d logouts are held.", st.Held),
			Fix:    "Check that the identity provider is reachable from this server; sign-in opens by itself once it answers.",
		}, true
	case lost > 0:
		return SetupCheck{
			ID: "sso_discovery", Label: "Identity provider", Status: "warn",
			Detail: fmt.Sprintf("%d identity-provider logouts received before discovery were not applied.", lost),
			Fix:    "The sub in these rows is not verified: check each person at the identity provider first, then revoke their sessions; the audit action session.revoke.hold names them.",
		}, true
	}
	return SetupCheck{}, false
}

// appendSSODiscoveryCheck adds the sso_discovery row when there is one. A nil authenticator and the zero value
// add nothing.
func appendSSODiscoveryCheck(checks []SetupCheck, a *oidc.Authenticator) []SetupCheck {
	if a == nil {
		return checks
	}
	if chk, ok := ssoDiscoveryCheck(a.Pending(), a.LogoutQueueStats()); ok {
		checks = append(checks, chk)
	}
	return checks
}
