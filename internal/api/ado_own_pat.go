// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// ado_own_pat.go owns the STORED half of token_mode own_pat: a personal access token a person created in Azure DevOps and
// pasted into Wardyn, on a row where nothing signs in. The run-time half (the resolve that injects it) is
// runs_dispatch_ado_own_pat.go.
// WHAT WARDYN CAN CHECK, AND WHAT IT CANNOT. Before storing a token Wardyn asks Azure DevOps who it belongs to
// (connectionData) and refuses one that is not the caller's, or that the organisation does not accept. It cannot read a
// pasted token's scopes or expiry, so the person enters the expiry they chose, held to the row's pat_max_days, and the run
// is held to its capabilities by the proxy's own request check as on every other mode. It cannot revoke the token either:
// Remove deletes Wardyn's copy only.
// ONE PERSON'S, NEVER SHARED. The token is stored in the person's own namespace under a sealed name
// (wardyn-harness-adoown-<row>-oauth), read list-first with no operator fallback, and never given to the sandbox: the
// proxy adds it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoOwnPATPrefix is this mode's reserved-name segment. Distinct from the
// Entra sign-in's "ado" (the fifth character differs), so no row id can make
// the two names collide.
const adoOwnPATPrefix = "adoown"

// adoOwnPATExpiringWindow is how long before its expiry an own token reads
// "expiring": a working week, enough to create and paste a new one.
const adoOwnPATExpiringWindow = 7 * 24 * time.Hour

// adoOwnPATMaxTokenLen bounds a pasted value. A personal access token is a few
// dozen characters; this only stops an unbounded paste reaching a header.
const adoOwnPATMaxTokenLen = 512

// adoOwnPATAPIBase is where the identity check calls Azure DevOps Services.
// A variable only so the tests can point it at the fake.
var adoOwnPATAPIBase = "https://dev.azure.com"

// adoOwnPATGraphBase is where the object-id check calls the Azure DevOps
// Services Graph API. A variable only so the tests can point it at the fake.
var adoOwnPATGraphBase = "https://vssps.dev.azure.com"

// adoOwnPATTransport carries the identity check. A variable only so the tests
// can reach a fake Azure DevOps Server by its host name.
var adoOwnPATTransport = http.DefaultTransport

// The door's refusals. The canon ones are the approved mock's (own-token
// errors); the rest name what the caller can do.
const (
	adoOwnPATUnknownRowRefusal     = "No Azure DevOps provider row you may use takes your own token at this address"
	adoOwnPATTooLongRefusal        = "This token expires after the %d-day limit your administrator set."
	adoOwnPATExpiryPastRefusal     = "Enter the date this token expires; it must be after today."
	adoOwnPATRejectedRefusal       = "Azure DevOps didn't accept this token."
	adoOwnPATRequestRefusedRefusal = "Azure DevOps refused Wardyn's request, not your token. Ask your admin to report this."
	adoOwnPATMismatchRefusal       = "This token belongs to a different Azure DevOps account than yours."
	adoOwnPATUnavailableRefusal    = "Wardyn couldn't reach Azure DevOps to check this token. Try again in a moment."
	adoOwnPATTokenInvalidRefusal   = "Paste the token itself: one value, with no spaces"
	// Nothing was compared, so the mismatch
	// sentence would be untrue.
	adoOwnPATNoEmailRefusal = "Your Wardyn sign-in has no email address, so Wardyn can't check that this token is yours."
)

// adoOwnPATSecretName is the sealed store name holding one person's own token
// for one row. Callers must have validated rowID (adoEntraValidRowID).
func adoOwnPATSecretName(rowID string) string {
	if !adoEntraValidRowID(rowID) {
		panic("api: adoOwnPATSecretName called with an unvalidated provider row id")
	}
	return "wardyn-harness-" + adoOwnPATPrefix + "-" + rowID + "-oauth"
}

// adoOwnPATBlob is the stored token. Org is the organisation Azure DevOps
// accepted it for; ExpiresOn is the start (00:00 UTC) of the day the person
// said it expires, which is when Wardyn stops using it — never later than
// Azure DevOps would.
type adoOwnPATBlob struct {
	Token     string    `json:"token"`
	Org       string    `json:"org"`
	ExpiresOn time.Time `json:"expires_on"`
	StoredAt  time.Time `json:"stored_at"`
	// RefusedAt is when Azure DevOps first answered this token with a refusal
	// before its expiry (stampADOOwnPATRefused). Set once; a re-paste is a new
	// blob and clears it. Informational: injection carries on until ExpiresOn.
	RefusedAt *time.Time `json:"refused_at,omitempty"`
}

func (b adoOwnPATBlob) valid() bool {
	return b.Token != "" && b.Org != "" && !b.ExpiresOn.IsZero()
}

func (b adoOwnPATBlob) expired(now time.Time) bool { return !now.Before(b.ExpiresOn) }

// isADOOwnPATRow reports whether row is one where each person adds their own
// token: Azure DevOps, the entra lane, per_user, token_mode own_pat.
func isADOOwnPATRow(row types.GitProvider) bool {
	return row.Kind == types.GitProviderAzureDevOps && laneAllowed(row, types.GitLaneEntra) && row.Entra != nil &&
		row.CredentialSource == types.CredentialSourcePerUser && row.Entra.TokenMode == types.ADOTokenModeOwnPAT
}

// readADOOwnPAT loads owner's own token for one row. The owner's own list comes
// first, and the read is owner-only as well: For(owner).Get falls back to the
// operator's row by contract, and one person's token must never answer for
// another. An empty owner reads nothing.
func (s *Server) readADOOwnPAT(ctx context.Context, owner, rowID string) (adoOwnPATBlob, bool, error) {
	if s.cfg.Secrets == nil || owner == "" {
		return adoOwnPATBlob{}, false, nil
	}
	if !adoEntraValidRowID(rowID) {
		return adoOwnPATBlob{}, false, fmt.Errorf("azure devops provider row id %q is not a usable store name", rowID)
	}
	name := adoOwnPATSecretName(rowID)
	st := s.cfg.Secrets.For(owner)
	own, err := st.List(ctx)
	if err != nil {
		return adoOwnPATBlob{}, false, fmt.Errorf("list own azure devops token: %w", err)
	}
	if !slices.Contains(own, name) {
		return adoOwnPATBlob{}, false, nil
	}
	readCtx, _ := secretstore.GrantRead(ctx, true) // own row only, even when it is deleted after the List
	raw, err := st.Get(readCtx, name)
	if errors.Is(err, secretstore.ErrNotFound) {
		return adoOwnPATBlob{}, false, nil
	}
	if err != nil {
		return adoOwnPATBlob{}, false, fmt.Errorf("read own azure devops token: %w", err)
	}
	var blob adoOwnPATBlob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return adoOwnPATBlob{}, false, fmt.Errorf("parse own azure devops token: %w", err)
	}
	if !blob.valid() {
		return adoOwnPATBlob{}, false, nil
	}
	return blob, true, nil
}

// adoOwnPATRowFor finds the enabled own-token row the caller may use whose
// address (SCMAccess.Org) is org. A row the caller may not use is answered as
// no row at all (D-6).
func (s *Server) adoOwnPATRowFor(ctx context.Context, org string) (types.GitProvider, bool, error) {
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return types.GitProvider{}, false, err
	}
	var rows []types.GitProvider
	for _, row := range gitProviderRows(sc) {
		if !row.Disabled && isADOOwnTokenRow(row) && adoEntraValidRowID(row.ID) && adoOrgDisplay(row) == org {
			rows = append(rows, row)
		}
	}
	rows = capVisible(ctx, s, capWorkspaceProvider, rows, func(r types.GitProvider) string { return r.ID })
	if len(rows) == 0 {
		return types.GitProvider{}, false, nil
	}
	return rows[0], true, nil
}

// adoOwnPATRequest is PUT /me/scm/azure-devops/token's body. Org is the row's
// address as /me/scm-access names it; ExpiresOn is the date the person chose
// in Azure DevOps (YYYY-MM-DD).
type adoOwnPATRequest struct {
	Org       string `json:"org"`
	Token     string `json:"token"`
	ExpiresOn string `json:"expires_on"`
}

// mountADOOwnPATRoutes mounts the own-token doors on the authenticated human
// group, beside /me/scm-access. Both refuse a caller with no session subject.
func (s *Server) mountADOOwnPATRoutes(r chi.Router) {
	r.Put("/me/scm/azure-devops/token", s.handlePutADOOwnPAT)
	r.Delete("/me/scm/azure-devops/token", s.handleDeleteADOOwnPAT)
}

// handlePutADOOwnPAT stores the caller's own token for one row, after three
// checks in this order: the expiry the person entered is after today and
// within the row's pat_max_days; Azure DevOps accepts the token for the row's
// organisation; and the account it names is the caller's. The answer is the
// row's fresh /me/scm-access entry.
func (s *Server) handlePutADOOwnPAT(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	subject := oidcHumanFromContext(ctx)
	if subject == "" {
		writeErrorReason(w, http.StatusForbidden, reasonADOSignInNoSession, adoSignInNoSessionRefusal)
		return
	}
	r, ok := s.beginRequestWrite(w, r, subject)
	if !ok {
		return
	}
	ctx = r.Context()
	var req adoOwnPATRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	row, org, identityURL, ok := s.adoOwnPATDoorRow(w, r, req.Org)
	if !ok {
		return
	}
	now := s.cfg.Now().UTC()
	expiresOn, ok := adoOwnPATExpiry(w, req.ExpiresOn, now, row.Entra.PATDays())
	if !ok {
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" || len(token) > adoOwnPATMaxTokenLen || strings.ContainsFunc(token, isSpaceOrControl) {
		writeErrorReason(w, http.StatusBadRequest, reasonADOOwnPATTokenInvalid, adoOwnPATTokenInvalidRefusal)
		return
	}
	audit := map[string]any{"provider_row": row.ID, "organisation": org, "expires_on": expiresOn.Format(time.DateOnly)}
	owner, err := s.adoOwnPATOwner(ctx, identityURL, token)
	switch {
	case errors.Is(err, errADOOwnPATRejected):
		audit["reason"] = reasonADOOwnPATRejected
		s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnStore, row.ID, "failure", audit)
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonADOOwnPATRejected, adoOwnPATRejectedRefusal)
		return
	case errors.Is(err, errADOOwnPATRequestRefused):
		slog.WarnContext(ctx, "wardynd: Azure DevOps refused the own-token identity request", slog.String("row", row.ID), slog.Any("err", err))
		audit["reason"] = reasonADOOwnPATRequestRefused
		s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnStore, row.ID, "failure", audit)
		writeErrorReason(w, http.StatusBadGateway, reasonADOOwnPATRequestRefused, adoOwnPATRequestRefusedRefusal)
		return
	case err != nil:
		slog.WarnContext(ctx, "wardynd: the Azure DevOps own-token check did not complete", slog.String("row", row.ID), slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonADOOwnPATCheckUnavailable, adoOwnPATUnavailableRefusal)
		return
	}
	// Bound by object id first, where the caller's is known and the token may
	// read Graph (Services only: a Server row has no Graph door); else by name.
	bound := row.Entra != nil && s.adoOwnPATBoundByObjectID(ctx, subject, org, owner.descriptor, token)
	if basis := adoOwnPATMismatch(owner.names, oidcEmailFromContext(ctx)); !bound && basis != "" {
		// Never the account the token named: the refusal and the audit row say
		// only that it is not the caller's.
		audit["reason"], audit["basis"] = "identity_mismatch", basis
		s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnStore, row.ID, "failure", audit)
		body := adoOwnPATMismatchRefusal
		if basis == "no_email" {
			body = adoOwnPATNoEmailRefusal
		}
		writeErrorReason(w, http.StatusForbidden, reasonADOOwnPATIdentityMismatch, body)
		return
	}
	blob := adoOwnPATBlob{Token: token, Org: org, ExpiresOn: expiresOn, StoredAt: now}
	raw, _ := json.Marshal(blob)
	unlock := adoOwnPATWriteLock(subject)
	err = s.putOwned(ctx, subject, func(ctx context.Context) error {
		return s.cfg.Secrets.For(subject).Put(ctx, adoOwnPATSecretName(row.ID), raw)
	})
	unlock()
	if err != nil {
		s.auditRowNotWritten(ctx, err, types.ActorHuman, subject, subject, adoOwnPATSecretName(row.ID))
		writeServerError(w, r, "store the Azure DevOps token", err)
		return
	}
	audit["bound_by"] = "name"
	if bound {
		audit["bound_by"] = "object_id" // the basis only, never the id
	}
	s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnStore, row.ID, "success", audit)
	s.resolvePendingADOOwnPATHolds(ctx, subject, row.ID)
	access, err := s.scmAccessForOwnPAT(ctx, row, subject)
	if err != nil {
		writeServerError(w, r, "read Azure DevOps access", err)
		return
	}
	writeJSON(w, http.StatusOK, access)
}

// handleDeleteADOOwnPAT deletes the caller's own token for the address at ?org=. Wardyn cannot revoke it in Azure
// DevOps; the person does that themselves.
// It is a cleanup, not a use (#1479), so it does not ask whether the row may still take a token: it looks at EVERY Azure
// DevOps row on that address, whatever its state (disabled, denied to the caller, switched away from own-token, a Server
// row), and deletes the caller's sealed name for each row whose name appears in the caller's OWN list. It never parses a
// blob and never reads through For(subject).Get, which falls back to the operator's row. A person whose access was
// withdrawn can therefore still remove what they hold; the paste (PUT) and every credential use stay strict.
// Answers: 204 when something was deleted, or when a row the caller may use holds nothing of theirs (removal is
// idempotent); otherwise the same 404 an address with no row gives, with no audit row.
func (s *Server) handleDeleteADOOwnPAT(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	subject := oidcHumanFromContext(ctx)
	if subject == "" {
		writeErrorReason(w, http.StatusForbidden, reasonADOSignInNoSession, adoSignInNoSessionRefusal)
		return
	}
	org := r.URL.Query().Get("org")
	if s.cfg.Store == nil || s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusNotFound, reasonADOOwnPATUnknownRow, adoOwnPATUnknownRowRefusal)
		return
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "read site config", err)
		return
	}
	var rows []types.GitProvider
	var states []string
	for _, row := range gitProviderRows(sc) {
		if row.Kind == types.GitProviderAzureDevOps && adoEntraValidRowID(row.ID) && adoOrgDisplay(row) == org {
			rows = append(rows, row)
			states = append(states, s.adoOwnPATRowState(ctx, row))
		}
	}
	// Held across the read and the deletes, like the paste's write: a stamp
	// mid-rewrite must not put a removed token back.
	defer adoOwnPATWriteLock(subject)()
	view := s.cfg.Secrets.For(subject)
	held, err := view.List(secretstore.WithPurpose(ctx, secretstore.PurposeStatus))
	if err != nil {
		writeServerError(w, r, "list the Azure DevOps token", err)
		return
	}
	deleted := false
	for i, row := range rows {
		name := adoOwnPATSecretName(row.ID)
		if !slices.Contains(held, name) {
			continue
		}
		data := map[string]any{"provider_row": row.ID, "organisation": org, "row_state": states[i]}
		if err := view.Delete(ctx, name); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			data["reason"] = "store_error"
			s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnDelete, row.ID, "failure", data)
			writeServerError(w, r, "delete the Azure DevOps token", err)
			return
		}
		s.auditADOOwnPAT(ctx, subject, adoPATAuditOwnDelete, row.ID, "success", data)
		deleted = true
	}
	if !deleted {
		if _, usable, err := s.adoOwnPATRowFor(ctx, org); err != nil || !usable {
			if err != nil {
				writeServerError(w, r, "read site config", err)
				return
			}
			writeErrorReason(w, http.StatusNotFound, reasonADOOwnPATUnknownRow, adoOwnPATUnknownRowRefusal)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// adoOwnPATRowState is what the cleanup's audit row says about the row it
// deleted a token for: "" when the caller may still use it, else why not.
func (s *Server) adoOwnPATRowState(ctx context.Context, row types.GitProvider) string {
	switch {
	case row.Disabled:
		return "disabled"
	case !isADOOwnTokenRow(row):
		return "not_own_token"
	case len(capVisible(ctx, s, capWorkspaceProvider, []types.GitProvider{row}, func(r types.GitProvider) string { return r.ID })) == 0:
		return "capability_denied"
	}
	return ""
}

// adoOwnPATDoorRow resolves the row both doors act on, its organisation (a
// Services organisation or a Server collection) and where its identity check
// asks. Unknown, disabled, not own-token, or not the caller's to use all answer
// the same 404.
func (s *Server) adoOwnPATDoorRow(w http.ResponseWriter, r *http.Request, orgKey string) (types.GitProvider, string, string, bool) {
	if s.cfg.Store == nil || s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusNotFound, reasonADOOwnPATUnknownRow, adoOwnPATUnknownRowRefusal)
		return types.GitProvider{}, "", "", false
	}
	row, found, err := s.adoOwnPATRowFor(r.Context(), orgKey)
	if err != nil {
		writeServerError(w, r, "read site config", err)
		return types.GitProvider{}, "", "", false
	}
	identityURL, org, ok := adoOwnPATTarget(row)
	if !found || !ok {
		writeErrorReason(w, http.StatusNotFound, reasonADOOwnPATUnknownRow, adoOwnPATUnknownRowRefusal)
		return types.GitProvider{}, "", "", false
	}
	return row, org, identityURL, true
}

// adoOwnPATExpiry parses the date the person entered and holds it to (today,
// today + maxDays]. Days are UTC calendar days.
func adoOwnPATExpiry(w http.ResponseWriter, raw string, now time.Time, maxDays int) (time.Time, bool) {
	day, err := time.Parse(time.DateOnly, strings.TrimSpace(raw))
	today := now.Truncate(24 * time.Hour)
	if err != nil || !day.After(today) {
		writeErrorReason(w, http.StatusBadRequest, reasonADOOwnPATExpiryInvalid, adoOwnPATExpiryPastRefusal)
		return time.Time{}, false
	}
	if day.After(today.AddDate(0, 0, maxDays)) {
		writeErrorReason(w, http.StatusBadRequest, reasonADOOwnPATExpiryTooLong, fmt.Sprintf(adoOwnPATTooLongRefusal, maxDays))
		return time.Time{}, false
	}
	return day, true
}

func isSpaceOrControl(r rune) bool { return r <= ' ' || r == 0x7f }

// ── the identity check ─────────────────────────────────────────────────────

var (
	// errADOOwnPATRejected: Azure DevOps answered and did not accept the token
	// for this organisation (revoked, mistyped, another organisation's), or
	// named nobody.
	errADOOwnPATRejected = errors.New("azure devops did not accept the token")
	// errADOOwnPATRequestRefused: Azure DevOps answered 400, refusing the request
	// itself; that says nothing about the token, so it is never stamped refused.
	errADOOwnPATRequestRefused = errors.New("azure devops refused the request, not the token")
	// errADOOwnPATUnavailable: the check did not complete; nothing is known
	// about the token.
	errADOOwnPATUnavailable = errors.New("the azure devops token check did not complete")
)

// adoOwnPATOwner asks Azure DevOps, with the token itself, who it
// authenticates as, at identityURL (adoOwnPATTarget): connectionData's
// authenticatedUser, whose properties name the owner — Account, the sign-in
// name (an email on Services, DOMAIN\user on Server), and Mail, the account's
// email where the directory has one. It returns the ones present, and the
// owner's subjectDescriptor when Azure DevOps gave one. Any answer but a 200
// naming at least one is a refusal, except a transient status (adoPATTransientStatus), which say nothing
// about the token, and a 400, which refuses the request rather than the token (errADOOwnPATRequestRefused).
func (s *Server) adoOwnPATOwner(ctx context.Context, identityURL, token string) (adoOwnPATOwnerInfo, error) {
	resp, err := adoOwnPATGet(ctx, identityURL, token)
	if err != nil {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: %w", errADOOwnPATUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if adoPATTransientStatus(resp.StatusCode) {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: HTTP %d", errADOOwnPATUnavailable, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusBadRequest {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: HTTP %d", errADOOwnPATRequestRefused, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: HTTP %d", errADOOwnPATRejected, resp.StatusCode)
	}
	var body struct {
		AuthenticatedUser struct {
			SubjectDescriptor string `json:"subjectDescriptor"`
			Properties        map[string]struct {
				Value string `json:"$value"`
			} `json:"properties"`
		} `json:"authenticatedUser"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<18))
	if err != nil {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: %w", errADOOwnPATUnavailable, err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: unparseable connectionData", errADOOwnPATRejected)
	}
	info := adoOwnPATOwnerInfo{descriptor: strings.TrimSpace(body.AuthenticatedUser.SubjectDescriptor)}
	for _, key := range []string{"Account", "Mail"} {
		if v := strings.TrimSpace(body.AuthenticatedUser.Properties[key].Value); v != "" {
			info.names = append(info.names, v)
		}
	}
	if len(info.names) == 0 {
		return adoOwnPATOwnerInfo{}, fmt.Errorf("%w: connectionData named no account", errADOOwnPATRejected)
	}
	return info, nil
}

// adoOwnPATOwnerInfo is what connectionData says about a token's owner: the
// names it gave, and the subjectDescriptor the Graph lookup takes.
type adoOwnPATOwnerInfo struct {
	names      []string
	descriptor string
}

// adoOwnPATGet sends one GET carrying the token. No redirect is followed: the
// request carries the token, and Azure DevOps answers a token it does not
// accept with a redirect to its sign-in page.
func adoOwnPATGet(ctx context.Context, target, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", adoOwnPATHeaderValue(token))
	req.Header.Set("Accept", "application/json")
	client := &http.Client{
		Transport:     adoOwnPATTransport,
		Timeout:       adoEntraRedeemTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client.Do(req)
}

// oidcObjectIDCtxKey carries the Entra object id of the verified SSO session
// ("" on another issuer, or a session written before the field). humanOrAdminAuth
// publishes it beside the display name, outside withHumanIdentity: the token
// lane, which shares that function, has none to publish. An identity input for
// the bind below; nothing logs it, audits it or echoes it.
type oidcObjectIDCtxKey struct{}

func withOIDCObjectID(ctx context.Context, oid string) context.Context {
	return context.WithValue(ctx, oidcObjectIDCtxKey{}, oid)
}

func oidcObjectIDFromContext(ctx context.Context) string {
	o, _ := ctx.Value(oidcObjectIDCtxKey{}).(string)
	return o
}

// adoOwnPATBoundByObjectID reports whether the token's owner is the caller by
// Entra object id, the identity an email change or a UPN that differs from
// mail cannot move. The caller's object id is the one their sign-in carries
// (oidcObjectIDFromContext), else, only when the sign-in has none, the one their
// person row holds (a person set up by object id, #1195); with neither it answers false without calling Azure
// DevOps. Azure DevOps' Graph API, asked with the token itself, gives the
// owner's originId. Any failure — no descriptor, a 401 or 403 (the token lacks
// vso.graph), a bad body — answers false, and the caller falls back to the
// Account and Mail compare. No object id is logged or audited.
func (s *Server) adoOwnPATBoundByObjectID(ctx context.Context, subject, org, descriptor, token string) bool {
	if descriptor == "" {
		return false
	}
	// One identity, never the union: the sign-in's object id when it has one,
	// the person row's only when it has none.
	mine := oidcObjectIDFromContext(ctx)
	if mine == "" {
		if ps, ok := s.cfg.Store.(store.PersonStore); ok {
			if person, err := ps.GetPerson(ctx, subject); err == nil {
				mine = person.ObjectID
			}
		}
	}
	if mine == "" {
		return false
	}
	resp, err := adoOwnPATGet(ctx, adoOwnPATGraphBase+"/"+url.PathEscape(org)+"/_apis/graph/users/"+url.PathEscape(descriptor)+"?api-version=7.1-preview.1", token)
	if err != nil {
		slog.DebugContext(ctx, "wardynd: the Azure DevOps Graph lookup did not complete; binding by name", slog.Any("err", err))
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 500 {
		slog.DebugContext(ctx, "wardynd: the Azure DevOps Graph lookup failed; binding by name", slog.Int("status", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		OriginID string `json:"originId"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<18))
	if err != nil || json.Unmarshal(raw, &body) != nil {
		return false
	}
	origin := strings.TrimSpace(body.OriginID)
	return origin != "" && strings.EqualFold(origin, mine)
}

// adoOwnPATMismatch reports why a token's owner is not the caller, or "" when
// it is: one of the names connectionData gave its owner must equal the email of
// the caller's verified sign-in, case aside. A caller whose sign-in carries no
// email cannot be matched, so is refused ("no_email") rather than trusted.
func adoOwnPATMismatch(names []string, email string) string {
	email = strings.TrimSpace(email)
	switch {
	case email == "":
		return "no_email"
	case !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, email) }):
		return "account"
	}
	return ""
}

// adoOwnPATHeaderValue is the one wire shape a personal access token has:
// Basic, an empty user name and the token as the password.
func adoOwnPATHeaderValue(token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
}

// auditADOOwnPAT writes one of the own-token audit rows. data never carries
// the token, nor the account a mismatched token named.
func (s *Server) auditADOOwnPAT(ctx context.Context, actor, action, rowID, outcome string, data map[string]any) {
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorHuman, actor, action, adoOwnPATSecretName(rowID), outcome, mustJSON(data)))
}

// adoOwnPATWriteLock orders, per owner, the four writers of a stored own token in this process (a paste,
// handlePutADOOwnPAT; a removal, handleDeleteADOOwnPAT; the refusal stamp; an admin's erase of the person's namespace,
// eraseLocked) so a stamp never writes an old token back over a fresh paste, nor a removed or erased one back into the
// store. Every writer touches one owner's namespace only, so the lock is that owner's: a secret-store call that stalls
// holds back that person's writers alone. It returns the unlock. The stamp reads and
// writes under it and only rewrites a record it just found, so it cannot create one. It is the INNERMOST of the three
// locks the erase takes (AWS SSO locks, Entra redemption lock, this) and none of its holders takes either of the others
// while holding it; keep that, or the erase can deadlock. The lock is in-process: what holds a second replica's writer
// back from resurrecting an erased token is the owner's erase generation (the paste and the stamp begin a fenced write,
// beginCredentialWrite, before they read). A removal is not an erase and is not fenced: a stamp on another replica can
// still leave one stale informational stamp the next paste clears. The GitHub own-token paste and removal (gh_own_pat.go)
// hold it too, on the same terms.
func adoOwnPATWriteLock(owner string) (unlock func()) {
	adoOwnPATWriteLocks.mu.Lock()
	l := adoOwnPATWriteLocks.m[owner]
	if l == nil {
		l = &adoOwnPATOwnerLock{}
		adoOwnPATWriteLocks.m[owner] = l
	}
	l.refs++
	adoOwnPATWriteLocks.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		adoOwnPATWriteLocks.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(adoOwnPATWriteLocks.m, owner)
		}
		adoOwnPATWriteLocks.mu.Unlock()
	}
}

// adoOwnPATOwnerLock is one owner's adoOwnPATWriteLock; refs counts its holders and waiters, so the entry is dropped
// when the last one leaves.
type adoOwnPATOwnerLock struct {
	mu   sync.Mutex
	refs int
}

// adoOwnPATWriteLocks holds the owners' locks that are held or waited on.
var adoOwnPATWriteLocks = struct {
	mu sync.Mutex
	m  map[string]*adoOwnPATOwnerLock
}{m: map[string]*adoOwnPATOwnerLock{}}

// stampADOOwnPATRefused records, once, that Azure DevOps refused owner's own token before its expiry: the proxy
// re-resolves it with stale_jti only after Azure DevOps answered the credential it held with a 401 class
// (egress/proxy/ado_refusal.go). The token is NOT marked dead, since a missing scope answers the same 401: injection
// carries on until the expiry, and the stamp plus one audit row on the own-token store action (reason upstream_refused)
// are all that changes. A token already stamped, removed, replaced or expired since blob was read is left alone.
// Before stamping, the token is put to the same accept-check a paste runs (connectionData at identityURL, one call per
// attempt, outside the lock): only a token Azure DevOps itself rejects is stamped. One that still authenticates, or a
// check that could not complete, stamps nothing.
func (s *Server) stampADOOwnPATRefused(ctx context.Context, claims *identity.Claims, sn adoEntraScopeSnapshot, blob adoOwnPATBlob, identityURL string) {
	ctx, err := s.beginCredentialWrite(ctx, sn.OwnerSubject)
	if err != nil {
		return
	}
	if _, err := s.adoOwnPATOwner(ctx, identityURL, blob.Token); !errors.Is(err, errADOOwnPATRejected) {
		return
	}
	defer adoOwnPATWriteLock(sn.OwnerSubject)()
	now := s.cfg.Now().UTC()
	cur, found, err := s.readADOOwnPAT(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), sn.OwnerSubject, sn.ProviderRowID)
	if err != nil || !found || cur.Token != blob.Token || cur.RefusedAt != nil || cur.expired(now) {
		return
	}
	cur.RefusedAt = &now
	raw, _ := json.Marshal(cur)
	if err := s.putOwned(ctx, sn.OwnerSubject, func(ctx context.Context) error {
		return s.cfg.Secrets.For(sn.OwnerSubject).Put(ctx, adoOwnPATSecretName(sn.ProviderRowID), raw)
	}); err != nil {
		slog.WarnContext(ctx, "wardynd: could not record that Azure DevOps refused an own token", slog.String("row", sn.ProviderRowID), slog.Any("err", err))
		s.auditRowNotWritten(ctx, err, types.ActorAgent, claims.SPIFFEID, sn.OwnerSubject, adoOwnPATSecretName(sn.ProviderRowID))
		// A stamp that may have landed is never tried again (RefusedAt stops
		// every later one above), so the refusal's row is written now.
		if !errors.Is(err, secretstore.ErrRowNotWritten) {
			return
		}
	}
	s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID, adoPATAuditOwnStore,
		adoOwnPATSecretName(sn.ProviderRowID), "failure", mustJSON(map[string]any{
			"provider_row": sn.ProviderRowID, "organisation": sn.Organisation, "owner": sn.OwnerSubject,
			"expires_on": cur.ExpiresOn.Format(time.DateOnly), "reason": adoOwnPATAuditUpstreamRefused,
		})))
}

// adoOwnPATAuditUpstreamRefused is the own-token store row's reason when Azure
// DevOps refused the token before its expiry.
const adoOwnPATAuditUpstreamRefused = "upstream_refused"

// resolvePendingADOOwnPATHolds answers every PENDING Azure DevOps sign-in
// request of owner's for this row once a token is stored: a run held because
// its own token expired resumes with the new one. Every one, whenever it was
// raised: only an expired token raises it, and the one just stored is not. A
// request raised while the identity check ran would otherwise be missed.
// Best-effort; a request left pending ages out, and its run fails with the
// hold's reason.
func (s *Server) resolvePendingADOOwnPATHolds(ctx context.Context, owner, rowID string) {
	resolver, ok := s.cfg.Store.(reauthResolver)
	if s.cfg.Approvals == nil || !ok {
		return
	}
	rows, err := s.cfg.Approvals.List(ctx, types.ApprovalPending)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not list pending Azure DevOps sign-in requests after a token was added", slog.Any("err", err))
		return
	}
	for _, ap := range rows {
		sc, ok := adoSignInScope(ap)
		if !ok || sc.Owner != owner || sc.ProviderID != rowID {
			continue
		}
		ev := s.auditEvent(&ap.RunID, types.ActorHuman, owner, "credential.reauth.resolve", ap.ID.String(), "success",
			mustJSON(map[string]any{"approval_id": ap.ID, "owner": owner, "resolved_by": owner, "provider": adoApprovalLane}))
		if _, err := resolver.ResolveReauthApproval(ctx, ap.ID, types.ApprovalDecision{
			State: types.ApprovalApproved, DecidedBy: owner, Reason: "added a new token",
		}, ev); err == nil {
			s.approvalClosed(ctx, ap.RunID)
		}
	}
}

// ── what the dialog asks the person to create ──────────────────────────────

// adoTokenPageScope is one scope as Azure DevOps' own token page offers it: the
// area it is ticked under, the level's label, and the level's rank within that
// area (the page takes one level per area).
type adoTokenPageScope struct {
	area, level string
	rank        int
}

// adoTokenPageScopes names every scope a capability can map to in Azure
// DevOps' wording. A scope missing here is shown by its own name rather than
// dropped, so the list never asks for less than a run could hold.
var adoTokenPageScopes = map[string]adoTokenPageScope{
	"vso.analytics":                   {"Analytics", "Read", 1},
	"vso.build":                       {"Build", "Read", 1},
	"vso.build_execute":               {"Build", "Read & execute", 2},
	"vso.code":                        {"Code", "Read", 1},
	"vso.code_write":                  {"Code", "Read & write", 2},
	"vso.code_manage":                 {"Code", "Read, write, & manage", 3},
	"vso.graph":                       {"Graph", "Read", 1},
	"vso.graph_manage":                {"Graph", "Read & manage", 2},
	"vso.identity":                    {"Identity", "Read", 1},
	"vso.identity_manage":             {"Identity", "Read & manage", 2},
	"vso.memberentitlementmanagement": {"Member Entitlement Management", "Read", 1},
	"vso.packaging":                   {"Packaging", "Read", 1},
	"vso.packaging_write":             {"Packaging", "Read & write", 2},
	"vso.packaging_manage":            {"Packaging", "Read, write, & manage", 3},
	"vso.profile":                     {"User Profile", "Read", 1},
	"vso.project":                     {"Project and Team", "Read", 1},
	"vso.project_manage":              {"Project and Team", "Read, write, & manage", 3},
	"vso.release":                     {"Release", "Read", 1},
	"vso.release_execute":             {"Release", "Read, write, & execute", 2},
	"vso.release_manage":              {"Release", "Read, write, execute, & manage", 3},
	"vso.securefiles_read":            {"Secure Files", "Read", 1},
	"vso.security_manage":             {"Security", "Manage", 1},
	"vso.serviceendpoint":             {"Service Connections", "Read", 1},
	"vso.serviceendpoint_manage":      {"Service Connections", "Read, query, & manage", 3},
	"vso.test":                        {"Test Management", "Read", 1},
	"vso.variablegroups_read":         {"Variable Groups", "Read", 1},
	"vso.wiki":                        {"Wiki", "Read", 1},
	"vso.wiki_write":                  {"Wiki", "Read & write", 2},
	"vso.work":                        {"Work Items", "Read", 1},
	"vso.work_write":                  {"Work Items", "Read & write", 2},
}

// adoOwnPATTokenScopes is what the person ticks on Azure DevOps' token page for
// a row: the scopes of its ceiling, one level per area (the widest), as
// "Area (Level)", sorted. nil when the ceiling maps to no scope.
func adoOwnPATTokenScopes(ceiling []adoscope.Capability) []string {
	scopes, err := adoscope.ScopesFor(ceiling)
	if err != nil {
		return nil
	}
	// vso.graph is asked for whatever the ceiling: the bind by object id reads
	// Graph with the token itself. Without it the bind falls back to the name.
	scopes = append(slices.Clone(scopes), adoscope.ResourceID+"/vso.graph")
	widest := map[string]adoTokenPageScope{}
	var out []string
	for _, q := range scopes {
		sc := strings.TrimPrefix(q, adoscope.ResourceID+"/")
		p, ok := adoTokenPageScopes[sc]
		if !ok {
			out = append(out, sc)
			continue
		}
		if cur, seen := widest[p.area]; !seen || p.rank > cur.rank {
			widest[p.area] = p
		}
	}
	for _, p := range widest {
		out = append(out, p.area+" ("+p.level+")")
	}
	slices.Sort(out)
	return out
}
