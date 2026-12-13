// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The RFC 8693 token exchange a registered portal calls (#1142): POST /api/v1/token, authenticated by the portal's own
// credential (HTTP Basic, client_id = the portal id, client_secret = its wdp_ credential), with the signed-in person's
// identity-provider token as subject_token. What comes back is an opaque delegated token (wdg_) that acts for that person
// for delegatedTokenTTL and cannot be refreshed or exchanged again.
//
// The portal may name the agent acting for the person with actor_token, a token the identity provider issued to the
// portal for that agent. It is on by default, with no setting, because it grants nothing: the agent is recorded on the
// delegated token and in data.via.actor of every row it writes, never authorised, and the person stays the owner at user
// reach. A request that names an actor was refused before, and one that names none is unchanged.

// delegatedTokenTTL is the delegated token's whole life (owner decision Q4:
// ten minutes, no refresh). A portal that needs longer exchanges the person's
// live token again, which proves the person is still signed in.
const delegatedTokenTTL = 10 * time.Minute

// The RFC 8693 / RFC 6749 wire names this endpoint speaks.
const (
	grantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeAccessToken   = "urn:ietf:params:oauth:token-type:access_token"
	tokenTypeIDToken       = "urn:ietf:params:oauth:token-type:id_token"
	tokenTypeJWT           = "urn:ietf:params:oauth:token-type:jwt"
)

// delegateActorPrefix names a portal as an audit actor ("delegate:<id>"), the
// shape deviceActor gives a device; isReservedPrincipal refuses it as a person.
const delegateActorPrefix = "delegate:"

// delegationAuthActor names the exchange's client-authentication boundary on
// its auth.fail rows, beside deviceAuthActor.
const delegationAuthActor = "wardyn/delegation"

func delegateActor(id uuid.UUID) string { return delegateActorPrefix + id.String() }

// exchangeBeforeMintHook runs once a console exchange is authorised and just before its mint: tests only,
// so a type can be deleted and made again between the choice and the mint.
var exchangeBeforeMintHook atomic.Pointer[func()]

// maxTokenExchangeBody bounds the form body: a subject token is a JWT of a few
// kilobytes; nothing legitimate comes near this.
const maxTokenExchangeBody = 64 << 10

// oauthError is RFC 6749 §5.2's error body.
type oauthError struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="wardyn-delegation"`)
	}
	writeJSON(w, status, oauthError{Error: code, Description: desc})
}

// handleTokenExchange is POST /api/v1/token. Every refusal fails closed and
// mints nothing. The order is the security shape: the portal proves itself
// first (401 invalid_client), then the request is checked for shape, then the
// person's own token is verified exactly as a sign-in would admit them
// (400 invalid_grant), then the person's session cutoff and the portal's group
// scope are applied (400 invalid_grant / 403 access_denied), then any actor
// token naming the acting agent is verified (400 invalid_grant), and only then
// is a token minted. Every decision past client authentication writes a
// delegation.exchange row naming the portal.
func (s *Server) handleTokenExchange(w http.ResponseWriter, r *http.Request) {
	// The authority time, taken before the body is read — handleCreateAPIToken's
	// reason: created_at is compared to the person's session cutoff, and a
	// caller must not be able to stretch it past one.
	authorizedAt := s.cfg.Now().UTC()
	d, ds, ok := s.authenticateDelegate(w, r)
	if !ok {
		return
	}
	subjectToken, actorToken, ok := tokenExchangeForm(w, r)
	if !ok {
		return
	}
	// An issuer portal verifies the person's token against its own identity provider and never reaches the
	// console's sign-in code below (delegation_portal.go).
	if d.Issuer != "" {
		s.portalExchange(w, r, d, subjectToken, actorToken, authorizedAt)
		return
	}
	deny := func(status int, code, target, reason string) {
		s.recordAudit(r.Context(), s.auditEvent(nil, types.ActorSystem, delegateActor(d.ID), "delegation.exchange",
			target, "denied", mustJSON(map[string]any{"reason": reason})))
		writeOAuthError(w, status, code, "the subject token was refused")
	}
	if s.cfg.OIDC == nil {
		deny(http.StatusBadRequest, "invalid_grant", "", "sso_not_configured")
		return
	}
	if strings.HasPrefix(subjectToken, delegatedTokenPrefix) {
		deny(http.StatusBadRequest, "invalid_grant", "", "subject_token_delegated")
		return
	}
	sess, denied := s.cfg.OIDC.VerifySubjectToken(r, subjectToken, d.IdPClientID, s.isReservedPrincipal)
	if denied != "" {
		if denied == oidc.DenialIdentityDeactivated {
			s.auditAuthFailedAs(r, oidcCallbackActor, authFailedIdentityDeactivated)
		}
		deny(http.StatusBadRequest, "invalid_grant", "", denied)
		return
	}
	// The token's revocation sequence is read before the person's cutoff is checked, so a cut that lands
	// after the check still ends the token.
	issue, err := s.mintIssue(r.Context(), sess.Sub, authorizedAt)
	if err != nil {
		slog.ErrorContext(r.Context(), "api: revocation order lookup failed; token exchange refused", "error", err)
		s.metrics.authStoreErrorInc()
		s.consoleExchangeFailed(w, r, d.ID, sess.Sub, http.StatusServiceUnavailable, "temporarily_unavailable", "session revocation lookup failed", "revocation_order_lookup")
		return
	}
	if s.cfg.SessionRevocations != nil {
		revoked, err := s.cfg.SessionRevocations.IsSessionRevoked(r.Context(), sess.Sub, sess.Email, sess.IssuedAt)
		if err != nil {
			slog.ErrorContext(r.Context(), "api: session-revocation lookup failed; token exchange refused", "error", err)
			s.metrics.authStoreErrorInc()
			s.consoleExchangeFailed(w, r, d.ID, sess.Sub, http.StatusServiceUnavailable, "temporarily_unavailable", "session revocation lookup failed", "session_revocation_lookup")
			return
		}
		if revoked {
			deny(http.StatusBadRequest, "invalid_grant", sess.Sub, "session_revoked")
			return
		}
	}
	// The portal's scope is one group (owner decision Q5), matched against the
	// snapshot the person's own token just produced — never anything the
	// portal says.
	if !slices.Contains(sess.Groups, d.Group) {
		if !s.narrowRefusedExchange(w, r, sess, d.ID) {
			return
		}
		// groups_truncated says the snapshot was partial, so the refusal may be the
		// identity provider's cut rather than the person's membership (#2764).
		data := map[string]any{"reason": "outside_scope", "group": d.Group}
		if sess.GroupsTruncated {
			data["groups_truncated"] = true
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, types.ActorSystem, delegateActor(d.ID), "delegation.exchange",
			sess.Sub, "denied", mustJSON(data)))
		writeOAuthError(w, http.StatusForbidden, "access_denied", "this portal cannot act for this person")
		return
	}
	// The acting agent, only once the person is admitted, so a refused subject never verifies an actor.
	var actor *types.DelegationActor
	if actorToken != "" {
		a, denied := s.cfg.OIDC.VerifyActorToken(r, actorToken, d.IdPClientID, sess)
		if denied != "" {
			deny(http.StatusBadRequest, "invalid_grant", sess.Sub, denied)
			return
		}
		actor = &types.DelegationActor{Sub: a.Sub, Iss: a.Iss}
	}
	// The person's email and groups as this exchange carried them go on the record under this portal's id
	// before the token is issued, and a failed write refuses the exchange: a run this portal launches is
	// judged by them at the live doors, and a sign-in to Wardyn itself keeps its own record. A record from
	// a subject token issued after this one is kept.
	if pw, ok := s.cfg.Store.(principalGroupsWriter); ok {
		if err := pw.PutPrincipalGroups(r.Context(), sess.Sub, d.ID.String(), sess.Email, sess.Groups, sess.GroupsTruncated, sess.IssuedAt); err != nil {
			slog.ErrorContext(r.Context(), "api: record the exchange's groups failed; token exchange refused", "error", err)
			s.metrics.authStoreErrorInc()
			s.consoleExchangeFailed(w, r, d.ID, sess.Sub, http.StatusServiceUnavailable, "temporarily_unavailable", "sign-in record write failed", "sign_in_record_write")
			return
		}
	}
	if hook := exchangeBeforeMintHook.Load(); hook != nil {
		(*hook)()
	}
	raw := newBearer(delegatedTokenPrefix)
	t, err := ds.MintDelegatedToken(r.Context(), types.DelegatedToken{
		ID: uuid.New(), DelegateID: d.ID, Principal: sess.Sub, Email: sess.Email,
		UserType: sess.UserType, UserTypeIncarnation: sess.UserTypeIncarnation,
		Groups: sess.Groups, GroupsTruncated: sess.GroupsTruncated,
		CreatedAt: authorizedAt, ExpiresAt: authorizedAt.Add(delegatedTokenTTL), RevSeq: issue.Seq, Actor: actor,
	}, raw, authorizedAt)
	// The type the sign-in chose was deleted, or deleted and made again at its id, after it was chosen: the
	// refusal a sign-in naming a missing type gets.
	if errors.Is(err, store.ErrUserTypeReplaced) {
		deny(http.StatusBadRequest, "invalid_grant", sess.Sub, oidc.DenialUserTypeUnknown)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "api: mint delegated token failed", "error", err)
		s.consoleExchangeFailed(w, r, d.ID, sess.Sub, http.StatusInternalServerError, "server_error", "mint delegated token failed", "mint_delegated_token")
		return
	}
	s.cfg.OIDC.RecordAttach(r, sess)
	data := map[string]any{"grant": t.ID, "expires_at": t.ExpiresAt, "user_type": t.UserType, "role": sess.Role}
	if actor != nil {
		data["actor"] = actor
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, types.ActorSystem, delegateActor(d.ID), "delegation.exchange",
		t.Principal, "success", mustJSON(data)))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      raw,
		"issued_token_type": tokenTypeAccessToken,
		"token_type":        "Bearer",
		"expires_in":        int(delegatedTokenTTL / time.Second),
	})
}

// consoleExchangeFailed answers a failure of this server's own read or write on the console-issuer exchange,
// after the person's token verified, with the reply that step always gave and a delegation.exchange failure
// row naming the portal, the person, the OAuth code and the step. The row never carries the error.
func (s *Server) consoleExchangeFailed(w http.ResponseWriter, r *http.Request, portal uuid.UUID, target string, status int, code, desc, step string) {
	s.recordAudit(r.Context(), s.auditEvent(nil, types.ActorSystem, delegateActor(portal), "delegation.exchange",
		target, "failure", mustJSON(map[string]any{"reason": code, "cause": step})))
	writeOAuthError(w, status, code, desc)
}

// narrowRefusedExchange narrows the record of the person's last exchange through portal to the groups a
// verified subject token the portal's scope refused still carries, before the refusal: the token is the
// freshest word on what they hold, and no later exchange of theirs through the portal can be admitted to
// write it. Only an existing record is narrowed (store.PG.NarrowPrincipalGroups), so a person the portal
// never admitted gets none, and none gains a group. A failed write is answered 503 and reported false.
func (s *Server) narrowRefusedExchange(w http.ResponseWriter, r *http.Request, sess oidc.Session, portal uuid.UUID) bool {
	pn, ok := s.cfg.Store.(principalGroupsNarrower)
	if !ok {
		return true
	}
	if err := pn.NarrowPrincipalGroups(r.Context(), sess.Sub, portal.String(), sess.Groups, sess.GroupsTruncated, sess.IssuedAt); err != nil {
		slog.ErrorContext(r.Context(), "api: narrow the refused exchange's record failed; token exchange refused", "error", err)
		s.metrics.authStoreErrorInc()
		s.consoleExchangeFailed(w, r, portal, sess.Sub, http.StatusServiceUnavailable, "temporarily_unavailable", "sign-in record write failed", "refused_record_narrowing")
		return false
	}
	return true
}

// authenticateDelegate is the exchange's client authentication: HTTP Basic,
// the portal id as the user and its wdp_ credential as the password, resolved
// to a LIVE registered portal. Every failure is the same 401 invalid_client
// and an auth.fail row; a store failure is a 503.
func (s *Server) authenticateDelegate(w http.ResponseWriter, r *http.Request) (types.Delegate, store.DelegateStore, bool) {
	ds, ok := s.cfg.Store.(store.DelegateStore)
	if !ok {
		writeOAuthError(w, http.StatusNotImplemented, "server_error", "delegation requires the Postgres store backend")
		return types.Delegate{}, nil, false
	}
	refuse := func() (types.Delegate, store.DelegateStore, bool) {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "portal authentication failed")
		return types.Delegate{}, nil, false
	}
	id, secret, ok := r.BasicAuth()
	issuerPortal := strings.HasPrefix(secret, store.PortalCredentialPrefix)
	if !ok || !(strings.HasPrefix(secret, delegateCredentialPrefix) || issuerPortal) {
		s.auditAuthFailedAs(r, delegationAuthActor, "missing_client_credential")
		return refuse()
	}
	// Each prefix resolves only its own kind of portal: wdp_ a row with no issuer, wdi_ a row with one.
	var d types.Delegate
	var err error
	if issuerPortal {
		ps, okPS := s.cfg.Store.(store.PortalGrantStore)
		if !okPS {
			writeOAuthError(w, http.StatusNotImplemented, "server_error", "issuer portals require the Postgres store backend")
			return types.Delegate{}, nil, false
		}
		d, err = ps.GetIssuerDelegateByRaw(r.Context(), secret)
	} else {
		d, err = ds.GetDelegateByRaw(r.Context(), secret)
	}
	if errors.Is(err, store.ErrNotFound) {
		s.auditAuthFailedAs(r, delegationAuthActor, "invalid_client_credential")
		return refuse()
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "api: portal credential lookup failed", "error", err)
		s.metrics.authStoreErrorInc()
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "portal lookup failed")
		return types.Delegate{}, nil, false
	}
	if id != d.ID.String() {
		s.auditAuthFailedAs(r, delegationAuthActor, "invalid_client_credential")
		return refuse()
	}
	return d, ds, true
}

// tokenExchangeForm checks the exchange request's shape and returns its
// subject_token and its optional actor_token (empty when the portal named no
// acting agent). Only the form BODY is read: a token in a query string ends up
// in access logs.
//
// RFC 8693 section 2.1: actor_token_type is required with actor_token and must
// not appear without it; it takes the subject token's types.
func tokenExchangeForm(w http.ResponseWriter, r *http.Request) (subject, actor string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenExchangeBody)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "the body must be an application/x-www-form-urlencoded token request")
		return "", "", false
	}
	f := r.PostForm
	tokenTypes := []string{tokenTypeAccessToken, tokenTypeIDToken, tokenTypeJWT}
	switch {
	case f.Get("grant_type") != grantTypeTokenExchange:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only "+grantTypeTokenExchange+" is supported")
	case f.Get("requested_token_type") != "" && f.Get("requested_token_type") != tokenTypeAccessToken:
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "only an access token can be issued")
	case f.Get("subject_token") == "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "subject_token is required")
	case !slices.Contains(tokenTypes, f.Get("subject_token_type")):
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "subject_token_type must be an access token, an ID token or a JWT")
	case f.Has("actor_token") && f.Get("actor_token") == "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "actor_token is empty")
	case f.Get("actor_token") != "" && f.Get("actor_token_type") == "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "actor_token_type is required with actor_token")
	case f.Get("actor_token") == "" && f.Has("actor_token_type"):
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "actor_token_type is sent only with actor_token")
	case f.Get("actor_token") != "" && !slices.Contains(tokenTypes, f.Get("actor_token_type")):
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "actor_token_type must be an access token, an ID token or a JWT")
	default:
		return f.Get("subject_token"), f.Get("actor_token"), true
	}
	return "", "", false
}
