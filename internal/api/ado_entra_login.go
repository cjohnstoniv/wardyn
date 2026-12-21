// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// ado_entra_login.go makes the organisation's own console sign-in the PRIMARY way a person gets Azure
// DevOps access, with the dedicated sign-in (ado_entra.go) as the fallback: the console login is already
// an authorization-code flow against the organisation's Entra tenant, so the same request carries the
// Azure DevOps scopes and the same callback keeps the refresh token. WHEN THE LOGIN IS WIDENED, AND ONLY
// THEN: the Azure DevOps row must name the console's OWN sign-in application, in the sign-in tenant,
// since one authorization request yields one id_token from one app registration and binding a credential
// to a session is only sound when both come from it. A row naming any other tenant or client widens
// nothing, and the dedicated sign-in refuses it too (400 ado_sign_in_foreign_app). WITH NO ROW
// CONFIGURED, NOTHING HERE DOES ANYTHING: LoginScopes returns nil, the request is not widened and the
// callback stores nothing (TestLoginScopesAreEmptyWithoutAConfiguredRow). THE LOGIN IS NEVER AT RISK:
// every path here returns without complaint (a tenant that will not issue the scopes, declined consent, a
// wedged secret store).

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// adoEntraSourceLogin marks a credential acquired by the organisation's console
// sign-in; adoEntraSourceSignIn (ado_entra_store.go) marks one acquired by the
// dedicated sign-in. The pair is what lets a reader of the stored state tell
// "connected by the organisation's sign-in" from "connected by a person's own
// errand" — which is the difference between a deployment where this works out
// of the box and one where each person had to go and fix it themselves.
const adoEntraSourceLogin = "login"

// The Server IS the login-grant sink. Asserted here so a change to either side
// of the seam fails at compile time rather than by silently detaching the
// primary path and leaving only the fallback.
var _ oidc.LoginGrantSink = (*Server)(nil)

// LoginScopes implements the request half of oidc.LoginGrantSink: the extra scopes the console login
// should ask consent for. It returns the row's whole ceiling plus `offline_access`, never a subset:
// consent is the only narrowing that has any effect on this service (a later token request naming a
// subset is answered with everything consented), so the ceiling asked for here IS the reach the
// organisation grants, and asking for less would mean a second consent prompt later. `openid` is
// already in the login's base scopes. For a minted_pat row the ceiling is exactly adoscope.MintScopes
// (validate holds it to that): the two token permissions, never a capability, since a run's access
// lives in the token it creates; a bearer row's ceiling never names one.
//
// nil on every doubt: no source wired, no row, an unusable row, or a row against another tenant or
// application. A nil answer leaves the authorization request exactly as it was.
func (s *Server) LoginScopes(ctx context.Context) []string {
	cfg, ok := s.adoEntraForLogin(ctx, "compose the login request")
	if !ok {
		return nil
	}
	return append(slices.Clone(cfg.Scopes), entraOfflineAccessScope)
}

// LoginGrantGeneration snapshots masking erasure before the login token exchange,
// when no verified subject exists yet. Failure skips capture, never login.
func (s *Server) LoginGrantGeneration(ctx context.Context) (int64, error) {
	return s.cfg.MaskRegistry.GlobalGeneration(ctx)
}

// CaptureLoginGrant implements the capture half of oidc.LoginGrantSink: it stores the Azure DevOps
// refresh token the console login just earned. The identity binding is satisfied BY CONSTRUCTION here,
// not skipped: the dedicated sign-in must prove its id_token belongs to the session that started the
// flow because those are two flows; at login they are ONE, so subject is the verified id_token's own
// subject, with no second token to disagree, and the credential lands under that subject's own
// namespace and nowhere else. It reports nothing and refuses nothing: every early return below is a
// case where the person is signed in and simply has no Azure DevOps credential yet.
func (s *Server) CaptureLoginGrant(ctx context.Context, subject string, grant oidc.LoginGrant) {
	cfg, ok := s.adoEntraForLogin(ctx, "capture the login grant")
	if !ok || subject == "" || grant.RefreshToken == "" {
		return
	}
	// The GRANTED scopes, intersected with the row's ceiling. Reading the
	// granted string rather than assuming the request was honoured is the whole
	// discipline of this lane: the tenant decides, and it routinely grants a
	// different set than was asked for.
	usable := adoCaptureScopes(grant.Scope, cfg.Scopes)
	if len(usable) == 0 {
		// CONSENT DECLINED, or a tenant that will not issue these scopes. The
		// login has already succeeded and stays succeeded; there is simply
		// nothing durable to store.
		//
		// No audit row: this is one event per login per person on a tenant that
		// never issues them, so a row here would flood the trail of an
		// organisation that has not finished setting this up — and it records
		// nothing a reader cannot already see, since "this person has no Azure
		// DevOps credential" is exactly the absence of a stored blob. A capture
		// that HAD material and failed is audited, below.
		slog.DebugContext(ctx, "wardynd: the console login carried no Azure DevOps scopes; no credential captured",
			slog.String("row", cfg.RowID))
		return
	}

	// Mask BEFORE anything can log or persist it, merged until the store write
	// succeeds: a failed write leaves the credential already stored live.
	if err := s.cfg.MaskRegistry.MergeGlobal(grant.Generation, subject, adoEntraSecretName(cfg.RowID), []byte(grant.RefreshToken)); err != nil {
		slog.ErrorContext(ctx, "wardynd: the Azure DevOps sign-in token could not be recorded for masking; not stored",
			slog.String("row", cfg.RowID), slog.Any("err", err))
		s.auditADOCapture(ctx, subject, cfg.RowID, "failure", map[string]any{
			"reason": "store_error", "source": adoEntraSourceLogin,
			"tenant_id": cfg.TenantID, "client_id": cfg.ClientID,
		})
		return
	}

	now := s.cfg.Now()
	expiresAt := grant.Expiry.UTC()
	if expiresAt.IsZero() {
		expiresAt = now.UTC()
	}
	blob := adoEntraBlob{
		RefreshToken: grant.RefreshToken,
		Scopes:       usable,
		ExpiresAt:    expiresAt,
		TenantID:     cfg.TenantID,
		ClientID:     cfg.ClientID,
		Subject:      subject,
		CapturedAt:   now.UTC(),
		CapturedDBAt: s.databaseStamp(ctx, now),
		Source:       adoEntraSourceLogin,
	}
	// Under the same per-owner lock a redemption takes, so a login landing
	// while a redemption is persisting its rotation cannot interleave with it.
	// The resume of a run a resolved request held takes the run's lock, which must precede this sign-in
	// lock (db.LockOrder): it runs after the lock is released, the deferred calls running last-in first.
	var resolved []uuid.UUID
	parent := ctx
	defer func() { s.approvalsClosed(parent, resolved) }()
	ctx, unlock, err := s.lockADOSignIn(ctx, subject, cfg.RowID)
	if err == nil {
		defer unlock()
		err = s.storeADOEntraBlob(ctx, subject, cfg.RowID, blob)
	}
	if errors.Is(err, store.ErrIdentityDeactivated) {
		// A suspension overtook this login: nothing is stored, and the cookie it is about to be
		// given carries an epoch the suspension has already passed.
		slog.InfoContext(ctx, "wardynd: the Azure DevOps credential this login earned was not stored; the identity was suspended mid-login",
			slog.String("row", cfg.RowID))
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: storing the Azure DevOps credential this login earned failed; the person is signed in without one",
			slog.String("row", cfg.RowID), slog.Any("err", err))
		s.auditADOCapture(ctx, subject, cfg.RowID, "failure", map[string]any{
			"reason": "store_error", "source": adoEntraSourceLogin,
			"tenant_id": cfg.TenantID, "client_id": cfg.ClientID,
		})
		return
	}
	// The Merge above put the token on record; this retires what it replaced.
	if err := s.cfg.MaskRegistry.AddGlobal(grant.Generation, subject, adoEntraSecretName(cfg.RowID), s.cfg.Now(), []byte(grant.RefreshToken)); err != nil {
		slog.WarnContext(ctx, "wardynd: the replaced Azure DevOps sign-in token could not be retired", slog.String("row", cfg.RowID), slog.Any("err", err))
	}
	s.auditADOCapture(ctx, subject, cfg.RowID, "success", map[string]any{
		"tenant_id": cfg.TenantID, "client_id": cfg.ClientID,
		"scopes": usable, "source": adoEntraSourceLogin,
		"expires_at": blob.ExpiresAt.Format(time.RFC3339),
	})
	s.auditADOPATConnect(ctx, subject, cfg, usable, adoEntraSourceLogin)
	// After the capture row, never before: captured -> resolved -> retry.
	resolved = s.resolvePendingADOReauth(ctx, subject, cfg.RowID)
}

// adoEntraForLogin resolves the row for a LOGIN-TIME decision and applies the
// two conditions under which the login may be involved at all: the row must be
// usable, and it must name the console's own sign-in application in the sign-in
// tenant.
//
// Every refusal is SILENT at debug level rather than an error, and that is the
// point of separating it from resolveADOEntra (which answers a human who asked
// for this and therefore gets a sentence). This one runs on every login of
// every person on every deployment, including the overwhelming majority that
// have no Azure DevOps row at all; it must be unremarkable when it declines.
func (s *Server) adoEntraForLogin(ctx context.Context, what string) (ADOEntraConfig, bool) {
	if s.cfg.ADOEntra == nil {
		return ADOEntraConfig{}, false
	}
	cfg, found, err := s.cfg.ADOEntra(ctx)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: reading the Azure DevOps sign-in configuration failed; the console login is unaffected",
			slog.String("step", what), slog.Any("err", err))
		return ADOEntraConfig{}, false
	}
	if !found {
		return ADOEntraConfig{}, false
	}
	if err := cfg.validate(); err != nil {
		slog.WarnContext(ctx, "wardynd: the Azure DevOps sign-in configuration is unusable; the console login is unaffected",
			slog.String("step", what), slog.Any("err", err))
		return ADOEntraConfig{}, false
	}
	if !cfg.isLoginApplication() {
		// Not a failure here: a row against another tenant or application is
		// refused by the dedicated sign-in too (ado_sign_in_foreign_app), so
		// nothing connects through it. Widening the console login for it would
		// produce an id_token this deployment cannot bind a credential to.
		slog.DebugContext(ctx, "wardynd: the Azure DevOps row names another application, so the console login is not widened for it",
			slog.String("step", what), slog.String("row", cfg.RowID))
		return ADOEntraConfig{}, false
	}
	return cfg, true
}
