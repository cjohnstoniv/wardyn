// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// What the per-person Azure DevOps token console reads (#1428): the facts
// /me/scm-access adds to a row, a person's disconnect, and the tokens a run
// held. None of it carries a token value or an authorization id.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoPATAuditDisconnect is a person disconnecting their Azure DevOps sign-in.
const adoPATAuditDisconnect = "ado_pat.disconnect"

// ADOPATAccess is what /me/scm-access adds to a per-user row for the token
// console (the TS ADOPATAccess mirror). SCMAccess embeds it, so its fields sit
// beside SCMAccess's own on the wire. token_mode is SCMAccess's own field: a
// minted row reads "minted_pat" there, as an own-token row reads "own_pat".
type ADOPATAccess struct {
	// LastToken is the newest token Wardyn created for this person on this
	// row (minted_pat only), for the card's "last token" line.
	LastToken *adoLastToken `json:"last_token,omitempty"`
	// DefaultProfile is what a run on the row gets when its policy names no
	// Azure DevOps access: the row's default_profile, or
	// adoscope.ProfileDefault when it names none.
	DefaultProfile []adoscope.Capability `json:"default_profile,omitempty"`
}

// adoLastToken is when a person's newest token was created and, once its
// record is closed, when that was and how it ended: adoRunToken's fields, so
// the card tells a revoked token from an expired one, one whose revoke failed
// and one whose revoke is not confirmed yet.
type adoLastToken struct {
	CreatedAt     time.Time  `json:"created_at"`
	ValidTo       time.Time  `json:"valid_to"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	RevokeReason  string     `json:"revoke_reason,omitempty"`
	RevokeFailed  bool       `json:"revoke_failed,omitempty"`
	RevokePending bool       `json:"revoke_pending,omitempty"`
}

// adoTokenRevokeOutcome reads a token's record: failed when it was closed
// with a failed revoke on it, short of its expiry (the token lives to
// valid_to); pending when it is open with a failed revoke on it (the sweep
// tries again, so whether it still works is not known yet).
func adoTokenRevokeOutcome(p store.RunPAT) (failed, pending bool) {
	if p.LastError == "" {
		return false, false
	}
	if p.RevokedAt == nil {
		return false, true
	}
	return p.RevokeReason != adoPATRevokeExpired, false
}

// adoPATAccessFor fills the token console's facts on out, the row's SCMAccess:
// the default profile always, and for a minted row token_mode "minted_pat" and
// the last token. The last token is a display line, so a record that could not
// be read leaves it out rather than failing the whole answer.
func (s *Server) adoPATAccessFor(ctx context.Context, pr perUserADORow, subject string, minted bool, out *SCMAccess) {
	out.DefaultProfile = pr.row.Entra.Profile()
	if !minted {
		return
	}
	out.TokenMode = string(types.ADOTokenModeMintedPAT)
	st, ok := s.cfg.Store.(store.RunPATReader)
	if !ok || subject == "" {
		return
	}
	last, found, err := st.LastRunPAT(ctx, subject, pr.row.ID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: reading a person's last Azure DevOps token failed; the line is left out",
			slog.Any("err", err))
		return
	}
	if found {
		failed, pending := adoTokenRevokeOutcome(last)
		out.LastToken = &adoLastToken{CreatedAt: last.CreatedAt, ValidTo: last.ValidTo, RevokedAt: last.RevokedAt,
			RevokeReason: last.RevokeReason, RevokeFailed: failed, RevokePending: pending}
	}
}

// adoDisconnectTokensNotRevoked is the disconnect's answer when a run token
// it tried to revoke may still work.
const adoDisconnectTokensNotRevoked = "Your sign-in is disconnected, but Wardyn could not confirm that every token it created for your runs is revoked. Revoke them in Azure DevOps under Personal access tokens."

// handleADODisconnect is DELETE /scm/azure-devops/connection: the caller disconnects their own Azure DevOps sign-in. It
// revokes every live run token created in their name, forgets the stored sign-in, audits ado_pat.disconnect and answers
// 204, also when nothing was stored; 200 with tokens_revocation_failed and a detail when a token it tried to revoke may
// still work (Azure DevOps refused, or the revoke did not finish). It forgets what they stored under every Azure DevOps
// row, the usable one and any disabled or withdrawn from them; with no usable row and nothing held, it answers the same
// 404 as a deployment with no per-user row.
//
// A sign-in captured at console login (source "org") is captured again at the person's next login (CaptureLoginGrant,
// ado_entra_login.go); disconnect does not stop that.
func (s *Server) handleADODisconnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	subject := oidcHumanFromContext(ctx)
	if subject == "" {
		writeErrorReason(w, http.StatusForbidden, reasonADOSignInNoSession, adoSignInNoSessionRefusal)
		return
	}
	rowID, ok, err := s.adoDisconnectRow(ctx)
	if err != nil {
		writeServerError(w, r, "read the Azure DevOps sign-in configuration", err)
		return
	}
	// A cleanup, not a use (the own-token door's rule, handleDeleteADOOwnPAT): a row the caller
	// may no longer use still lets them remove the sign-in they stored under it, alongside the usable row.
	held, err := s.adoHeldSignInRows(ctx, subject)
	if err != nil {
		writeServerError(w, r, "read the Azure DevOps sign-in", err)
		return
	}
	var rowIDs []string
	if ok {
		rowIDs = []string{rowID}
	}
	for _, id := range held {
		if !slices.Contains(rowIDs, id) {
			rowIDs = append(rowIDs, id)
		}
	}
	if len(rowIDs) == 0 {
		writeErrorReason(w, http.StatusNotFound, reasonADOSignInUnconfigured, adoSignInUnconfiguredRefusal)
		return
	}
	// Revoke first: revoking a token redeems the sign-in this then forgets.
	// A token created while this runs revokes itself (adoSignInEnds).
	// end runs even on a panic, or the person's mints would self-revoke until restart.
	finish, err := s.beginADOSignInEnd(ctx, subject, adoPATRevokeDisconnect)
	revoked := false
	if err == nil {
		defer finish()
		revoked = s.revokeOwnerRunPATs(ctx, subject, adoPATRevokeDisconnect) == adoRevoked
	}
	for _, rowID := range rowIDs {
		removed := false
		if err == nil {
			removed, err = s.forgetADOSignIn(ctx, subject, rowID)
		}
		data, outcome := map[string]any{"provider_row": rowID, "removed": removed}, "success"
		if err != nil {
			data["error"], outcome = disconnectAuditStep(ctx, subject, rowID, err), "failure"
		}
		s.recordAudit(ctx, s.auditEvent(nil, types.ActorHuman, subject, adoPATAuditDisconnect, rowID, outcome, mustJSON(data)))
		if err != nil {
			break // the rows after it were never tried, so they get no row; a retry reaches them
		}
	}
	if db.LockRefused(err) {
		writeLockRefused(w, r, err)
		return
	}
	if err != nil {
		writeServerError(w, r, "forget the Azure DevOps sign-in", err)
		return
	}
	if !revoked {
		writeJSON(w, http.StatusOK, struct {
			TokensRevocationFailed bool   `json:"tokens_revocation_failed"`
			Detail                 string `json:"detail"`
		}{true, adoDisconnectTokensNotRevoked})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// disconnectAuditStep is the step a failed disconnect names in its audit row: a backend error can carry
// what the credential store holds, so the row says which step failed and the log keeps the cause.
func disconnectAuditStep(ctx context.Context, subject, rowID string, err error) string {
	step := auditStepForgetADOSignIn
	if db.LockRefused(err) {
		step = auditStepADOSignInLock
	}
	return auditStep(ctx, step, err, slog.String("subject", subject), slog.String("provider_row", rowID))
}

// adoDisconnectRow is the Entra sign-in row the caller may use; ok=false when
// there is none. An own-token row is never it: its stored token is deleted on
// its own route, and choosing it would forget the wrong secret.
func (s *Server) adoDisconnectRow(ctx context.Context) (string, bool, error) {
	if s.cfg.Store == nil {
		return "", false, nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return "", false, err
	}
	all, err := s.perUserADORows(ctx, sc)
	if err != nil {
		return "", false, err
	}
	all = slices.DeleteFunc(all, func(pr perUserADORow) bool { return isADOOwnTokenRow(pr.row) })
	rows := capVisible(ctx, s, capWorkspaceProvider, all, func(pr perUserADORow) string { return pr.row.ID })
	if len(rows) == 0 {
		return "", false, nil
	}
	return rows[0].row.ID, true, nil
}

// adoHeldSignInRows is every Azure DevOps row, whatever its state, under which owner's OWN list
// holds a stored sign-in, including one under a row no longer in site config. It never reads through For(owner).Get, which falls back to the operator's row.
func (s *Server) adoHeldSignInRows(ctx context.Context, owner string) ([]string, error) {
	if s.cfg.Store == nil || s.cfg.Secrets == nil {
		return nil, nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return nil, err
	}
	held, err := s.cfg.Secrets.For(owner).List(secretstore.WithPurpose(ctx, secretstore.PurposeStatus))
	if err != nil {
		return nil, err
	}
	var rows []string
	for _, row := range gitProviderRows(sc) {
		if row.Kind == types.GitProviderAzureDevOps && adoEntraValidRowID(row.ID) && slices.Contains(held, adoEntraSecretName(row.ID)) {
			rows = append(rows, row.ID)
		}
	}
	// A sign-in stored under a row since deleted from site config is still the person's to forget.
	for _, name := range held {
		if id, ok := adoEntraRowIDFromSecretName(name); ok && !slices.Contains(rows, id) {
			rows = append(rows, id)
		}
	}
	return rows, nil
}

// forgetADOSignIn deletes owner's stored sign-in for rowID and drops any
// access token held for them. removed reports whether one was stored.
func (s *Server) forgetADOSignIn(ctx context.Context, owner, rowID string) (removed bool, err error) {
	err = s.eraseADOSignIn(ctx, owner, rowID, func(ctx context.Context) error {
		if s.cfg.Secrets == nil {
			return nil
		}
		st, name := s.cfg.Secrets.For(owner), adoEntraSecretName(rowID)
		own, err := st.List(ctx)
		if err != nil || !slices.Contains(own, name) {
			return err
		}
		if err := st.Delete(ctx, name); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// eraseADOSignIn runs del, which deletes owner's stored Azure DevOps sign-in,
// under the redemption lock for rowID, and forgets the access tokens cached
// for owner before releasing it. A redemption in flight either finishes first
// (and del deletes its rotated refresh token, the forget its cached token) or
// starts after, reads the store under the lock and finds nothing. The lock is
// taken even when rowID is "" (no sign-in row configured): the key is then
// merely unshared, and every caller takes it in the same place in the order
// (see eraseLocked).
func (s *Server) eraseADOSignIn(ctx context.Context, owner, rowID string, del func(ctx context.Context) error) error {
	ctx, unlock, err := s.lockADOSignIn(ctx, owner, rowID)
	if err != nil {
		return err
	}
	defer unlock()
	defer s.adoEntraTokens.forget(owner) // runs before the unlock
	return del(ctx)
}

// adoSignInRowID is the row this deployment's Azure DevOps sign-in redeems
// for: "" with no error when none is configured, and an error when the
// configuration cannot be read, which an erase must not proceed past.
func (s *Server) adoSignInRowID(ctx context.Context) (string, error) {
	if s.cfg.ADOEntra == nil {
		return "", nil
	}
	cfg, found, err := s.cfg.ADOEntra(ctx)
	if err != nil || !found {
		return "", err
	}
	return cfg.RowID, nil
}

// adoSignInEnds counts, per person, the disconnects and erases of their
// Azure DevOps sign-in. revokeOwnerRunPATs revokes the tokens recorded when it
// lists them; a mint that redeemed before the sign-in was deleted can record
// its token after that. mintRunPAT reads the count before it redeems and
// checks it after it records: a count that moved, or an end still running,
// means the token was created across an end, and the mint revokes it itself.
//
// The count is in Postgres (ado_signin_ends) when the store keeps one, so a mint on any
// replica sees an end begun on any other; adoSignInEnds is the in-process count of a store
// without it.
type adoSignInEnds struct {
	mu sync.Mutex
	m  map[string]*adoSignInEnd
}

// adoSignInEnd is one person's count: gen moves at each end's start and
// finish, active counts ends still running, reason is the last one's revoke
// reason. An entry is never removed, so a count read earlier is never
// mistaken for an unchanged one.
type adoSignInEnd struct {
	gen    uint64
	active int
	reason string
}

// begin marks the start of an end of owner's sign-in; the returned func marks
// its finish.
func (c *adoSignInEnds) begin(owner, reason string) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*adoSignInEnd{}
	}
	e := c.m[owner]
	if e == nil {
		e = &adoSignInEnd{}
		c.m[owner] = e
	}
	e.gen++
	e.active++
	e.reason = reason
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		e.gen++
		e.active--
	}
}

// read is owner's count now.
func (c *adoSignInEnds) read(owner string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[owner]; e != nil {
		return e.gen
	}
	return 0
}

// since reports whether an end of owner's sign-in started, finished or is
// still running since read returned gen, and that end's revoke reason.
func (c *adoSignInEnds) since(owner string, gen uint64) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[owner]
	if e == nil || (e.gen == gen && e.active == 0) {
		return "", false
	}
	return e.reason, true
}

// revokeRunPATCreatedAcrossEnd revokes a token mintRunPAT recorded while its
// owner's sign-in was ending, with the access token the mint still holds (the
// stored sign-in may already be gone), and closes its row.
func (s *Server) revokeRunPATCreatedAcrossEnd(ctx context.Context, st store.RunPATStore, client adoPATClient,
	accessToken string, p store.RunPAT, reason string,
) {
	data := map[string]any{"reason": reason, "authorization_id": p.AuthorizationID, "owner": p.Owner,
		"provider_row": p.ProviderRowID, "organisation": p.Org}
	err := client.Revoke(ctx, p.Org, accessToken, p.AuthorizationID.String())
	var pe *adoPATError
	if err == nil || (errors.As(err, &pe) && pe.Status == http.StatusNotFound) {
		if s.closeRunPAT(ctx, st, p, reason, "") {
			s.recordAudit(ctx, s.auditEvent(&p.RunID, types.ActorSystem, "wardynd", adoPATAuditRevoke,
				p.AuthorizationID.String(), "success", mustJSON(data)))
		}
		return
	}
	// Nothing can redeem the sign-in again to retry: the token lives to its
	// valid_to, and its record says so.
	data["error"], data["abandoned"] = auditStep(ctx, auditStepRevokeToken, err, slog.String("run_id", p.RunID.String()),
		slog.String("authorization_id", p.AuthorizationID.String())), true
	s.recordAudit(ctx, s.auditEvent(&p.RunID, types.ActorSystem, "wardynd", adoPATAuditRevokeFailed,
		p.AuthorizationID.String(), "failure", mustJSON(data)))
	s.closeRunPAT(ctx, st, p, reason, err.Error())
}

// adoRunToken is one token a run held (GET /runs/{id}/ado-tokens): a row of
// ado_run_pats without its authorization id, owner or organisation.
type adoRunToken struct {
	CreatedAt time.Time `json:"created_at"`
	ValidTo   time.Time `json:"valid_to"`
	// Scope is the token's scope names as stored (ado_run_pats.scope split on
	// single spaces, e.g. ["vso.code","vso.project"]): what it could do, so a
	// reader can tell a token that a wider one replaced from a plain renewal.
	// Names only, never a token value.
	Scope     []string   `json:"scope"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// RevokeReason is L2's revoke reason, as written: run_end, kill, pause,
	// drift, disconnect, offboarding, upstream_401, sweep, unrecorded or
	// ends_unreadable (a token minted but never handed to the run), or
	// expired (the token reached valid_to; RevokedAt is then when its record
	// was closed, not a revoke).
	RevokeReason string `json:"revoke_reason,omitempty"`
	// RevokeFailed: the record was closed with a failed revoke on it, short of
	// its expiry, so the token lives to ValidTo on its own.
	RevokeFailed bool `json:"revoke_failed,omitempty"`
	// RevokePending: the record is open with a failed revoke on it; the sweep
	// tries again, so whether the token still works is not known yet.
	RevokePending bool `json:"revoke_pending,omitempty"`
}

// handleListRunADOTokens is GET /runs/{id}/ado-tokens: every token the run
// held, oldest first, [] for none. The owner or an admin, like GET /runs/{id},
// whose 404 everyone else gets (D-6).
func (s *Server) handleListRunADOTokens(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForInspectOrStop(w, r, id)
	if !ok {
		return
	}
	out := []adoRunToken{}
	st, ok := s.cfg.Store.(store.RunPATReader)
	if !ok {
		writeJSON(w, http.StatusOK, out)
		return
	}
	rows, err := st.ListRunPATs(r.Context(), run.ID)
	if err != nil {
		writeServerError(w, r, "read the run's Azure DevOps tokens", err)
		return
	}
	for _, p := range rows {
		failed, pending := adoTokenRevokeOutcome(p)
		out = append(out, adoRunToken{
			CreatedAt: p.CreatedAt, ValidTo: p.ValidTo, Scope: strings.Split(p.Scope, " "), RevokedAt: p.RevokedAt, RevokeReason: p.RevokeReason,
			RevokeFailed: failed, RevokePending: pending,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
