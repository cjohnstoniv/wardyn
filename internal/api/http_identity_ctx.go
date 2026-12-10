// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/identity"
)

// claimsCtxKey carries the verified run claims through the internal handlers.
type claimsCtxKey struct{}

// localPrincipalCtxKey carries the local host mode operator principal placed by
// humanOrAdminAuth so principalFromRequest can attribute admin-gated actions to
// the local operator without an OIDC session or an X-Wardyn-Principal header.
type localPrincipalCtxKey struct{}

func withLocalPrincipal(ctx context.Context, p string) context.Context {
	return context.WithValue(ctx, localPrincipalCtxKey{}, p)
}

func localPrincipalFromContext(ctx context.Context) string {
	p, _ := ctx.Value(localPrincipalCtxKey{}).(string)
	return p
}

// oidcHumanCtxKey carries the VERIFIED OIDC session principal (IdP "sub") that
// humanOrAdminAuth resolved for a valid SSO session. actorFromRequest reads this
// instead of re-deriving it from the oidc package's private context key, so the
// auth middleware is the single place that trusts oidc, and human attribution is
// unit-testable without minting a real signed session cookie.
type oidcHumanCtxKey struct{}

func withOIDCHuman(ctx context.Context, sub string) context.Context {
	return context.WithValue(ctx, oidcHumanCtxKey{}, sub)
}

func oidcHumanFromContext(ctx context.Context) string {
	p, _ := ctx.Value(oidcHumanCtxKey{}).(string)
	return p
}

// oidcEmailCtxKey carries the email claim of the same verified OIDC session,
// published by humanOrAdminAuth next to the principal. requireOperator reads it
// (never oidc's own context key) for the same reason oidcHumanCtxKey exists: the
// auth middleware stays the single place that trusts the oidc package, and the
// role gate is unit-testable without minting a signed session cookie.
type oidcEmailCtxKey struct{}

func withOIDCEmail(ctx context.Context, email string) context.Context {
	return context.WithValue(ctx, oidcEmailCtxKey{}, email)
}

func oidcEmailFromContext(ctx context.Context) string {
	e, _ := ctx.Value(oidcEmailCtxKey{}).(string)
	return e
}

// oidcNameCtxKey carries the display-name claim of the same verified OIDC
// session, for /me and nothing else: the console header shows it, no gate
// reads it, no log line carries it (the same hygiene as the email above).
// Published only by the SSO branch of humanOrAdminAuth — the api-token lane
// snapshots no name (api_tokens has no such column) and /me's consumer falls
// back to the email there.
type oidcNameCtxKey struct{}

func withOIDCName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, oidcNameCtxKey{}, name)
}

func oidcNameFromContext(ctx context.Context) string {
	n, _ := ctx.Value(oidcNameCtxKey{}).(string)
	return n
}

// oidcRoleCtxKey carries the Wardyn role (oidc.RoleAdmin / oidc.RoleUser)
// derived for the same verified OIDC session, published by humanOrAdminAuth next
// to the principal/email for the same reason those two keys exist: isOperator
// reads this (never oidc's own context key) so the auth middleware stays the
// single place that trusts the oidc package, and stays unit-testable without
// minting a signed session cookie.
type oidcRoleCtxKey struct{}

func withOIDCRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, oidcRoleCtxKey{}, role)
}

func oidcRoleFromContext(ctx context.Context) string {
	r, _ := ctx.Value(oidcRoleCtxKey{}).(string)
	return r
}

// oidcGroupsCtxKey carries the login-time group snapshot of the same verified
// OIDC session (oidc.Session.Groups), published by humanOrAdminAuth next to the
// principal/email/role and for the same reason those keys exist: the auth
// middleware stays the single place that trusts the oidc package. It is what a
// `group`-subject capability grant matches against — see capabilities.go.
//
// Nil and empty are different (see oidc.GroupsFromContext). Empty: the IdP sent
// no usable group identity, and group grants genuinely do not apply. Nil:
// either there is no SSO session at all, or the human holds a PRE-0.6 cookie
// that predates the field. A caller that already knows a session is present
// must read nil as "snapshot unavailable, re-login required" and surface it as
// groups_snapshot_stale — never as "this human has no groups", which would
// silently withhold every group grant they hold and be unexplainable from the
// admin side.
type oidcGroupsCtxKey struct{}

func withOIDCGroups(ctx context.Context, groups []string) context.Context {
	return context.WithValue(ctx, oidcGroupsCtxKey{}, groups)
}

func oidcGroupsFromContext(ctx context.Context) []string {
	g, _ := ctx.Value(oidcGroupsCtxKey{}).([]string)
	return g
}

// oidcGroupsTruncatedCtxKey carries the truncation bit of that same
// snapshot: sessionGroups sorts the group union and drops the
// alphabetically-last entries once it hits the cookie byte cap, so a human in
// enough groups holds a snapshot that is present, non-nil, and INCOMPLETE.
//
// A truncated snapshot is exactly as unanswerable as a nil one and every group
// -scoped decision must treat it that way. It matters most at the governance
// ceiling: a member whose walling group fell off the cap would resolve to the
// DEPLOYMENT ceiling with no refusal and no audit line — the tier simply
// evaporates. It rides beside the snapshot rather than inside it because the
// snapshot's own type has no room for "and there were more".
//
// Published by BOTH auth branches through withHumanIdentity: the SSO branch
// from the cookie's own bit, the api-token branch from the column stamped at
// mint (a NULL there — a pre-0.7 token — counts as TRUE, fail-closed).
type oidcGroupsTruncatedCtxKey struct{}

func withOIDCGroupsTruncated(ctx context.Context, truncated bool) context.Context {
	return context.WithValue(ctx, oidcGroupsTruncatedCtxKey{}, truncated)
}

func oidcGroupsTruncatedFromContext(ctx context.Context) bool {
	t, _ := ctx.Value(oidcGroupsTruncatedCtxKey{}).(bool)
	return t
}

// oidcExpiryCtxKey carries the same verified OIDC session's expiry, published
// by humanOrAdminAuth next to the principal/email/role for the same reason
// those keys exist: the auth middleware stays the single place that trusts the
// oidc package, and /me (the session-expiry warning) is unit-testable
// without minting a signed session cookie. Zero when there is no SSO session.
type oidcExpiryCtxKey struct{}

func withOIDCExpiry(ctx context.Context, expiry time.Time) context.Context {
	return context.WithValue(ctx, oidcExpiryCtxKey{}, expiry)
}

func oidcExpiryFromContext(ctx context.Context) time.Time {
	t, _ := ctx.Value(oidcExpiryCtxKey{}).(time.Time)
	return t
}

// withHumanIdentity publishes the six keys that TOGETHER describe an
// authenticated human: who they are (sub), the email an admin may have written
// a grant against, the role isOperator gates on, their user type, the group
// snapshot the capability resolver matches, and whether that snapshot is
// COMPLETE. It exists so the SSO-session branch and the api-token branch of
// humanOrAdminAuth cannot DRIFT: an identity key added to one path and
// forgotten on the other is exactly how a token would silently resolve to a
// different permission set than the session that minted it — and for a DENY
// grant, silently resolving to "no match" is a breach, not a degradation. Both
// branches call this and nothing else.
//
// groupsTruncated is a parameter rather than something derived from groups
// because it CANNOT be derived: a truncated snapshot and a complete one are
// both non-nil slices of plausible group names. Only the minting side knows,
// which is why it is stamped into the cookie and into the token row.
//
// Session EXPIRY is deliberately NOT here. It is a property of a cookie, not of
// an identity: an api token has no session to expire, so the key stays zero for
// one and is set by the SSO branch alone (see oidcExpiryCtxKey).
func withHumanIdentity(ctx context.Context, sub, email, role, userType string, groups []string, groupsTruncated bool) context.Context {
	ctx = withOIDCHuman(ctx, sub)
	ctx = withOIDCEmail(ctx, email)
	ctx = withOIDCRole(ctx, role)
	ctx = withOIDCUserType(ctx, userType)
	ctx = withOIDCGroupsTruncated(ctx, groupsTruncated)
	return withOIDCGroups(ctx, groups)
}

func contextWithClaims(ctx context.Context, c *identity.Claims) context.Context {
	return context.WithValue(audit.WithRunIdentity(audit.WithPolicyToken(ctx, c.RunID, c.JTI), c.Sub, c.Sponsor, c.SPIFFEID), claimsCtxKey{}, c) // rows it records carry the token's policy generation and run identity
}

// claimsFromContext returns the verified run claims placed by internalAuth.
func claimsFromContext(r *http.Request) (*identity.Claims, error) {
	c, ok := r.Context().Value(claimsCtxKey{}).(*identity.Claims)
	if !ok || c == nil {
		return nil, errors.New("api: missing run claims on context")
	}
	return c, nil
}
