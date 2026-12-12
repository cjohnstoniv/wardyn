// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Per-user API tokens (migration 0045): the THIRD auth branch of the public
// API, plus the self-service and admin CRUD around it.
//
// The problem it solves: before this, the only non-interactive credential was
// WARDYN_ADMIN_TOKEN — one shared string, deployment-wide admin, attributable to
// nobody. Every script and CI job that touched the API shared it, and the audit
// log recorded "admin-token" for all of them. An api token is the opposite: it
// belongs to ONE human, carries THEIR role, and is revocable on its own.
//
// The load-bearing property is that authenticating with one is indistinguishable
// downstream from authenticating with that human's SSO session. apiTokenAuth
// publishes the identity through withHumanIdentity — the same function the
// session branch calls — so ownership (AgentRun.CreatedBy), the admin gate
// (isOperator) and capability grants (capabilitySubjects) all bind to the owning
// human for free, with no per-feature token awareness anywhere. A token is NEVER
// the admin identity: minting one requires a verified human in the first place
// (handleCreateAPIToken), so there is no path by which the shared admin token
// becomes a per-user one.
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// apiTokenPrefix marks a bearer as a per-user api token rather than the shared
// admin token. It is a routing hint, not a secret and not a security boundary —
// the 256 bits after it are — but it buys two real things: a leaked token is
// greppable in a log or a repo scan, and the auth branch can skip a store round
// trip for every admin-token request.
const apiTokenPrefix = "wdn_"

// controllerTokenPrefix marks the bearer of an identity controller (a service identity created with controller:
// true). Only the mint picks it. verifyAPIToken refuses a token whose prefix does not match whether its owner is a
// controller, and a replica older than the prefix refuses it before any lookup.
const controllerTokenPrefix = "wdk_"

// apiTokenMaxPerPrincipal bounds how many LIVE tokens one human may hold — the
// same generous cap sshMaxKeysPerPrincipal applies to registered keys, against
// an accidental (or scripted) unbounded mint loop. Revoking one frees a slot.
const apiTokenMaxPerPrincipal = 20

// apiTokenNameMaxLen bounds the display name. A name is only ever echoed back to
// its owner and to an admin inventory screen, so this is length hygiene, not a
// parser.
const apiTokenNameMaxLen = 200

// apiTokenIDCtxKey carries the id of the api token that authenticated the
// current request, when one did. It is NOT an identity key — withHumanIdentity
// already published who the caller is, deliberately indistinguishably from a
// session — it answers the narrower question "was this request made with a
// token", which exactly one caller needs: handleCreateAPIToken, to refuse a
// token minting another token. Without that refusal, revoking a leaked token
// would not end the compromise, because the leaked token could already have
// minted a successor with the same powers and a different id.
type apiTokenIDCtxKey struct{}

func withAPITokenID(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, apiTokenIDCtxKey{}, id)
}

func apiTokenIDFromContext(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(apiTokenIDCtxKey{}).(uuid.UUID)
	return id
}

// cliSessionIDCtxKey carries the id of the CLI session whose access token authenticated the current request, when
// one did. A CLI token is replaced on every refresh, so a decision that must outlive the request binds to this id.
type cliSessionIDCtxKey struct{}

func withCLISessionID(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, cliSessionIDCtxKey{}, id)
}

// apiTokenKindCtxKey carries the kind of the api token that authenticated the current request.
type apiTokenKindCtxKey struct{}

// credentialBinding is the credential a decision that must outlive the request binds to: a CLI sign-in's
// access token binds to its session alone, because a refresh replaces the token and the session lives on;
// every other token, a cli_admin step-up included (it is never rotated and is revoked and expires on its
// own), binds to its own id. Both are uuid.Nil on a console session or the admin token.
func credentialBinding(ctx context.Context) (tokenID, sessionID uuid.UUID) {
	tokenID, sessionID = apiTokenIDFromContext(ctx), cliSessionIDFromContext(ctx)
	if kind, _ := ctx.Value(apiTokenKindCtxKey{}).(string); sessionID != uuid.Nil && kind == types.APITokenKindCLIAccess {
		tokenID = uuid.Nil
	} else {
		sessionID = uuid.Nil
	}
	return tokenID, sessionID
}

func cliSessionIDFromContext(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(cliSessionIDCtxKey{}).(uuid.UUID)
	return id
}

// apiTokenAuth is the third auth branch, mounted by humanOrAdminAuth in front of
// the admin bearer compare. A bearer carrying apiTokenPrefix is resolved against
// api_tokens (verifyAPIToken); anything else (and any request with no bearer at
// all) is handed straight to fallback, which is the pre-existing admin path.
//
// An UNRESOLVABLE prefixed token also falls through to fallback rather than
// answering 401 here, and that is deliberate on two counts. It keeps the branch
// from becoming an existence oracle (the store already collapses unknown,
// revoked and hash-mismatch into ErrNotFound; falling through collapses the
// response too — one 401 from one place). And it removes a footgun: an operator
// whose WARDYN_ADMIN_TOKEN happens to start with `wdn_` still authenticates,
// because the admin compare still gets to run. An inbound token is unresolvable
// here by design: it calls a run's inbound ports through the app gateway and is
// never a credential for this API, whoever holds it.
//
// A store FAILURE is not a rejection and must not fall through — falling
// through would turn a database outage into "your token is invalid", and worse,
// into an admin-token compare the caller never asked for. It fails closed with a
// 500 that says the lookup failed, not that the credential did.
//
// This branch emits auth.fail for one refusal only, a token whose principal is
// reserved (isReservedPrincipal): the holder presented a real credential, and
// falling through would record it as a wrong admin token.
func (s *Server) apiTokenAuth(next, fallback http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := bearerToken(r)
		if !ok {
			fallback.ServeHTTP(w, r)
			return
		}
		v, r, verdict := s.verifyAPIToken(w, r, tok, false)
		switch verdict {
		case tokenAnswered:
			return
		case tokenRefused:
			fallback.ServeHTTP(w, r)
			return
		}
		t := v.APIToken
		// A service identity's token is published at member reach on its route allow-list.
		if v.service != nil {
			s.serviceTokenAuth(w, r, t, *v.service, next)
			return
		}
		// The SAME five keys the session branch publishes, through the SAME
		// function, from the snapshot stamped when this token was minted. This is
		// what makes ownership, RBAC and capability grants bind to the owning
		// human with no token-specific code anywhere downstream.
		//
		// A NULL groups_truncated — a token minted before 0.7, when nothing
		// recorded the bit — reads as TRUNCATED. Its snapshot's
		// completeness is genuinely unknown, and the fail-OPEN reading would let
		// a legacy token shed a group-assigned governance profile the cookie lane
		// already refuses to shed. The cost is one re-mint, and only on a
		// deployment that actually assigns profiles to groups — the resolver's
		// refusal is itself gated on a group-tier row existing at all.
		//
		// A cli_access token publishes the role user whatever the person's role: the same downward-only
		// clamp the user view applies (oidc contextWithPrincipal). Admin reach from the CLI is the 1-hour
		// cli_admin step-up (wardyn login --admin).
		role := t.Role
		if t.Kind == types.APITokenKindCLIAccess {
			role = oidc.RoleUser
		}
		ctx := withHumanIdentity(r.Context(), t.Principal, t.Email, role, t.UserType, t.Groups,
			t.GroupsTruncated == nil || *t.GroupsTruncated)
		ctx = withAPITokenID(oidc.WithRevocationSeq(ctx, t.Principal, t.RevSeq), t.ID)
		if t.CLISessionID != nil {
			ctx = withCLISessionID(ctx, *t.CLISessionID)
		}
		ctx = context.WithValue(ctx, apiTokenKindCtxKey{}, t.Kind)
		// An assistant token reaches only its allow-list. The check runs here, after the person is published,
		// so a refusal is recorded as the person's.
		if t.Kind == types.APITokenKindAssistant && !s.assistantScopeHolds(w, r.WithContext(ctx)) {
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// createAPITokenRequest is the POST /api/v1/me/tokens body.
type createAPITokenRequest struct {
	Name string `json:"name"`
	// TTLSeconds is the token's requested lifetime in seconds. Omitted or zero
	// means the deployment's WARDYN_API_TOKEN_MAX_TTL when one is set, else no
	// expiry; above that cap it is clamped to it; negative is a 400.
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// Kind is "api" (the default when omitted), "inbound" or "assistant". An inbound token calls the inbound ports
	// naming its owner and nothing on the API, and always expires (inboundTokenLifetime's rule). An assistant token
	// reaches only the assistant's read-only tools, always expires, and is accepted from a signed-in console session.
	Kind string `json:"kind,omitempty"`
}

// apiTokenMintKind is the kind a mint body asks for: api when it names none, or inbound. Anything else,
// a CLI kind included, is a 400: a CLI token is minted by a CLI sign-in only.
func apiTokenMintKind(w http.ResponseWriter, raw string) (string, bool) {
	switch raw {
	case "", types.APITokenKindAPI:
		return types.APITokenKindAPI, true
	case types.APITokenKindInbound:
		return types.APITokenKindInbound, true
	}
	writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "kind: must be api or inbound")
	return "", false
}

// apiTokenMaxTTLSeconds bounds a requested lifetime so the arithmetic below
// cannot overflow a Duration; a hundred years is no expiry in practice.
const apiTokenMaxTTLSeconds = 100 * 365 * 24 * 60 * 60

// apiTokenLifetime resolves a mint's requested TTL against the deployment cap.
// It returns the lifetime to stamp (0 = none), the lifetime that was asked for
// when the cap cut it down (0 = not clamped), and false after a 400.
func (s *Server) apiTokenLifetime(w http.ResponseWriter, requested int64) (life, clampedFrom time.Duration, ok bool) {
	if requested < 0 || requested > apiTokenMaxTTLSeconds {
		writeErrorReason(w, http.StatusBadRequest, reasonAPITokenTTLInvalid,
			fmt.Sprintf("ttl_seconds: must be between 0 and %d", apiTokenMaxTTLSeconds))
		return 0, 0, false
	}
	life = time.Duration(requested) * time.Second
	maxTTL := s.cfg.APITokenMaxTTL
	switch {
	case maxTTL <= 0:
		return life, 0, true
	case life == 0:
		return maxTTL, 0, true
	case life > maxTTL:
		return maxTTL, life, true
	}
	return life, 0, true
}

// handleCreateAPIToken is POST /api/v1/me/tokens: mint a token for the caller's
// OWN identity and return the plaintext exactly once.
//
// Two refusals guard the identity invariant, and both are 403 rather than a
// validation error because both are about WHO is asking, not what they sent:
//
//  1. No verified human on the context. That is the admin token, or local mode
//     — neither is a person, so there is no identity for a "per-user" token to
//     carry. Minting one anyway would produce a second admin-tier credential
//     attributable to nobody, which is the exact problem this feature exists to
//     remove.
//  2. The caller is itself a token. A token minting a successor token would make
//     revocation meaningless: pull the leaked credential and its child, minted
//     minutes after the leak, still works under a different id.
//
// apiTokenNoHumanRefusal is the ONE sentence this handler gives a caller with
// no live signed-in human behind the request — no verified human on the
// context at all, or a session the revocation lever cut off while the mint was
// in flight. Shared verbatim so the two arms cannot drift into an oracle that
// distinguishes "you were never signed in" from "your session was just
// revoked".
const apiTokenNoHumanRefusal = "An API token belongs to a signed-in human — sign in to the console and create one from Account, or keep using the admin token directly"

// apiTokenReservedRefusal is the 401 body for a token whose principal is
// reserved. The holder has the secret, so naming the token is no oracle; the
// cause stays in the auth.fail row.
const apiTokenReservedRefusal = "This API token can no longer be used — ask your Wardyn admin"

// apiTokenFeatureRefusal is the 403 body when the api_token feature is not
// available to the caller.
const apiTokenFeatureRefusal = "API tokens aren't available to you. Ask your admin."

func (s *Server) handleCreateAPIToken(w http.ResponseWriter, r *http.Request) {
	// The credential's authority time, stamped HERE — before a single byte of
	// the request body is read.
	//
	// created_at is not a display field: apiTokenAuth compares it against the
	// POST /sessions/revoke cutoff, so it means "the moment from which this
	// credential's authority runs". The authority was established upstream, by
	// the session gate that admitted this request (oidc.Middleware's
	// IsSessionRevoked). Stamping the row with s.cfg.Now() at INSERT time
	// instead put the field minutes or hours after the moment it stands for,
	// and the API server sets no ReadTimeout by design: a caller who holds the
	// mint request's body open across the lever got created_at AFTER the
	// cutoff, escaped the sweep's ListAPITokens snapshot exactly as before, and
	// passed the read-side check too — a permanent wdn_ credential surviving
	// the 204 the incident lever answered with.
	//
	// The whole client-controlled window lives between request admission and
	// this handler's store write; taking the timestamp at the top removes it,
	// because everything an attacker can stretch happens after this line.
	authorizedAt := s.cfg.Now().UTC()
	var req createAPITokenRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	sub, ok := s.mintGuards(w, r, "me.tokens")
	if !ok {
		return
	}
	name, ok := apiTokenName(w, req.Name)
	if !ok {
		return
	}
	kind, ok := apiTokenPersonKind(w, req.Kind)
	if !ok {
		return
	}
	// An assistant token is minted only while the assistant is on for this person, and, on every install, only while
	// no database session this server can see may be a server that does not hold it to its scope.
	if kind == types.APITokenKindAssistant {
		if ref := s.assistantPersonSwitch(r.Context(), types.AssistantCompose, types.AssistantReview); ref != nil {
			ref.write(w, r)
			return
		}
		if s.refuseAssistantMintPeers(w, r) {
			return
		}
	}
	// An inbound token always expires: at most 90 days, or the deployment's cap when lower. A person's never
	// takes the service tokens' own cap. An assistant token always expires too: 7 days by default, at most 30.
	lifetimeOf := s.apiTokenLifetime
	switch kind {
	case types.APITokenKindInbound:
		lifetimeOf = s.inboundTokenLifetime
	case types.APITokenKindAssistant:
		lifetimeOf = s.assistantTokenLifetime
	}
	lifetime, clampedFrom, ok := lifetimeOf(w, req.TTLSeconds)
	if !ok {
		return
	}
	row, ok := s.prepareMint(w, r, sub, authorizedAt, name, lifetime)
	if !ok {
		return
	}
	row.Kind = kind
	created, ok := s.insertAPIToken(w, r, row)
	if !ok {
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"token.create", created.ID.String(), "success", mustJSON(mintAuditDetail(created, clampedFrom, nil))))
	writeJSON(w, http.StatusCreated, created)
}

// mintGuards is the first half of the mint core that POST /me/tokens and an invitation's claim share:
// the checks on WHO is asking, each refusal byte-identical across the two doors. It returns the
// verified human the token would belong to. target is the door's name on a capability_feature
// denial, so the audit row says which door refused. Every caller stamps authorizedAt before reading its body,
// and asks for the lifetime, name and cap only after this passes.
func (s *Server) mintGuards(w http.ResponseWriter, r *http.Request, target string) (string, bool) {
	ctx := r.Context()
	sub := oidcHumanFromContext(ctx)
	if sub == "" {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenNoHuman, apiTokenNoHumanRefusal)
		return "", false
	}
	if apiTokenIDFromContext(ctx) != uuid.Nil {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenFromAPIToken,
			"an API token cannot create another API token — sign in to the console to mint one")
		return "", false
	}
	// The same refusal for a portal's delegated token (#1142): the allow-list
	// already keeps it off this route, and this keeps a list edit from turning
	// ten minutes of delegation into a permanent credential.
	if _, delegated := audit.DelegationFrom(ctx); delegated {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenFromDelegatedToken,
			"a delegated token cannot create an API token — sign in to the console to mint one")
		return "", false
	}
	// Member mode refuses, it does not clamp. store.RefreshAPITokenIdentity
	// (fired by OnLogin) re-stamps EVERY token of a principal with their freshly
	// derived role at the next sign-in, so a wdn_ token minted "as a member"
	// would silently become an admin one — a credential outliving the mode that
	// created it. See internal/api/membermode.go.
	if oidc.MemberModeFromContext(ctx) {
		writeErrorReason(w, http.StatusConflict, reasonAPITokenMemberModeMint, userViewMintRefusal)
		return "", false
	}
	// May this person mint a token at all (capFeature).
	if s.denyUserCapability(w, r, capFeature, featureAPIToken, target, apiTokenFeatureRefusal) {
		return "", false
	}
	return sub, true
}

// prepareMint is the second half of the mint core: the per-principal cap, the identity snapshot from
// the caller's session, and the late session re-check, then the row to insert. MintedBy stays empty: the
// owner minted it. The caller inserts the row, and nothing else may.
func (s *Server) prepareMint(w http.ResponseWriter, r *http.Request, sub string, authorizedAt time.Time, name string, lifetime time.Duration) (types.APIToken, bool) {
	ctx := r.Context()
	if s.apiTokenCapReached(w, r, sub) {
		return types.APIToken{}, false
	}

	// The identity SNAPSHOT. Role is the caller's REAL session role, copied
	// verbatim — NOT a two-valued isOperator re-derivation. This token
	// replays the human's WHOLE session identity through withHumanIdentity
	// (see the middleware above), not merely their foreign-run reach, so
	// collapsing a security_admin session to "member" here would make every
	// security-governance route unreachable by API or CLI for exactly the
	// persona whose surfaces ship API-first.
	//
	// Safe, and not by accident: the three consumers that turn a stamped role
	// into reach into someone else's run all require == oidc.RoleAdmin
	// (attach.go's ticket lane, uigateway.go, sshgateway.go), so a
	// security_admin stamp grants precisely zero run reach. The SSH-key and
	// attach-ticket stamps keep their never-stamp-anything-but-admin/member
	// derivation for the mirror-image reason — there, the role field means
	// foreign-run reach and nothing else.
	//
	// Fallback for a caller with no OIDC role on ctx: unreachable here (the
	// no-verified-human refusal above returned already), but RoleUser is the
	// fail-closed value if that ever changes.
	role := oidcRoleFromContext(ctx)
	if role == "" {
		role = oidc.RoleUser
	}
	// The user type rides beside the role, from the same session. A session
	// cookie always carries one (the codec refuses a cookie without it), so
	// the fallback is as unreachable as the role's; Standard user is what every
	// pre-0.8 token was backfilled to.
	userType := oidcUserTypeFromContext(ctx)
	if userType == "" {
		userType = types.UserTypeStandard
	}
	// The group snapshot's completeness marker, stamped from the MINTING
	// session's own bit (migration 0052's api_tokens.groups_truncated). The
	// token replays this snapshot into the very same capabilitySubjects the
	// ceiling resolver reads (apiTokenAuth above), so without the marker the
	// token lane re-imports exactly the tier evaporation the cookie codec bump
	// closed: a member in enough groups mints a token, the walling group is
	// missing from the frozen snapshot, and every API/CLI call quietly resolves
	// to the deployment ceiling.
	//
	// Addressed, because the column is three-valued: this row must be able to
	// say "known complete" (false) distinctly from a pre-0.7 row's "nobody
	// recorded it" (NULL). See types.APIToken.GroupsTruncated.
	groupsTruncated := oidcGroupsTruncatedFromContext(ctx)
	// The lever may have fired while this request was in flight. The gate that
	// admitted it ran in oidc.Middleware before the handler was entered, and
	// everything since — the body read, the quota list — is time an attacker
	// can stretch. Ask the same question the gate asked, as late as possible
	// and about the same instant the row will carry: is a session admitted at
	// authorizedAt now cut off?
	//
	// This does not replace the read-side check in apiTokenAuth above; the two
	// close different halves. A cutoff committed BEFORE this line refuses the
	// mint outright, so no dead credential is minted and no success audit row
	// claims one was. A cutoff committed AFTER it postdates authorizedAt, so
	// the row is born at-or-before the cutoff and never authenticates.
	//
	// The refusal is BYTE-IDENTICAL to the no-verified-human arm above: a
	// caller whose session the lever just killed is exactly a caller with no
	// signed-in human behind them, and answering differently would make this
	// handler an oracle for "that revoke has landed".
	//
	// An unanswerable check fails closed with the same 500 the store errors
	// below give — never as "not revoked".
	issue, ok := s.mintSessionLive(w, r, sub, authorizedAt)
	if !ok {
		return types.APIToken{}, false
	}
	var expiresAt *time.Time
	if lifetime > 0 {
		t := authorizedAt.Add(lifetime)
		expiresAt = &t
	}
	return types.APIToken{
		Principal:       sub,
		Email:           oidcEmailFromContext(ctx),
		Role:            role,
		UserType:        userType,
		Groups:          oidcGroupsFromContext(ctx),
		GroupsTruncated: &groupsTruncated,
		Name:            name,
		CreatedAt:       authorizedAt,
		ExpiresAt:       expiresAt,
		RevSeq:          issue.Seq,
	}, true
}

// mintSessionLive is the late session re-check both mint doors end on: false after writing the refusal when
// the minting person's session was cut off at or before authorizedAt (the same sentence as no signed-in
// human) or the check could not be answered (500). It returns the Issue the new credential records,
// read before the re-check so a cut that lands after it still orders above the credential.
func (s *Server) mintSessionLive(w http.ResponseWriter, r *http.Request, sub string, authorizedAt time.Time) (oidc.Issue, bool) {
	issue, ierr := s.mintIssue(r.Context(), sub, authorizedAt)
	if ierr != nil {
		writeServerError(w, r, "create api token", ierr)
		return oidc.Issue{}, false
	}
	if s.cfg.SessionRevocations == nil {
		return issue, true
	}
	revoked, rerr := oidc.IsRevoked(r.Context(), s.cfg.SessionRevocations, sub, oidcEmailFromContext(r.Context()), admittedIssue(r.Context(), sub, authorizedAt))
	if rerr != nil {
		writeServerError(w, r, "create api token", rerr)
		return oidc.Issue{}, false
	}
	if revoked {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenNoHuman, apiTokenNoHumanRefusal)
		return oidc.Issue{}, false
	}
	return issue, true
}

// mintAuditDetail is the data of a token.create row; an invitation's claim adds the invitation id.
func mintAuditDetail(created types.APIToken, clampedFrom time.Duration, invitation *uuid.UUID) map[string]any {
	detail := map[string]any{"name": created.Name, "role": created.Role, "user_type": created.UserType,
		"kind": cmp.Or(created.Kind, types.APITokenKindAPI)}
	if created.ExpiresAt != nil {
		detail["expires_at"] = created.ExpiresAt
	}
	if clampedFrom > 0 {
		detail["ttl_clamped_from_seconds"] = int64(clampedFrom / time.Second)
	}
	if invitation != nil {
		detail["invitation"] = invitation.String()
	}
	return detail
}

// apiTokenName is the trimmed display name, or false after a 422.
func apiTokenName(w http.ResponseWriter, raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	if len(name) > apiTokenNameMaxLen || !controlCharFree(name) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAPITokenNameInvalid, "name: invalid")
		return "", false
	}
	return name, true
}

// apiTokenCapReached answers the per-principal live cap, writing the refusal
// (or the 500) when it is reached. Both mint routes ask it BEFORE their late
// session-revocation re-check, so that check stays the last thing before the
// row.
func (s *Server) apiTokenCapReached(w http.ResponseWriter, r *http.Request, principal string) bool {
	existing, err := s.cfg.Store.ListAPITokensByPrincipal(r.Context(), principal)
	if err != nil {
		writeServerError(w, r, "list api tokens", err)
		return true
	}
	live := 0
	for _, e := range existing {
		if e.RevokedAt == nil && (e.ExpiresAt == nil || e.ExpiresAt.After(s.cfg.Now())) && !replacedByRotation(r.Context(), e) {
			live++
		}
	}
	if live >= apiTokenMaxPerPrincipal {
		writeCapReached(w, store.ErrAPITokenCap)
		return true
	}
	return false
}

// insertAPIToken is the store half of the self-service mint (its only caller,
// pinned by apitoken_mint_sites_test.go): a fresh plaintext and the row. The returned token carries the plaintext, and the 201 that
// writes it is the ONLY response that ever does — it is not stored, so a lost
// token is re-minted, never recovered. The insert counts the owner's live tokens
// again under the owner's cap lock (store.WithAdmissionCap).
func (s *Server) insertAPIToken(w http.ResponseWriter, r *http.Request, t types.APIToken) (types.APIToken, bool) {
	r = r.WithContext(store.WithAdmissionCap(r.Context(), apiTokenMaxPerPrincipal))
	plaintext := newBearer(apiTokenPrefix)
	t.ID = uuid.New()
	created, err := s.cfg.Store.CreateAPIToken(mintGuard(r.Context(), t), t, plaintext)
	if err != nil {
		writeServerError(w, r, "create api token", err)
		return types.APIToken{}, false
	}
	created.Token = plaintext
	return created, true
}

// handleListAPITokens is GET /api/v1/me/tokens: the caller's own tokens,
// paginated by ?limit=&offset= (see parseListPage). Revoked ones are INCLUDED
// (a human has to be able to SEE that the credential they retired is
// retired). No row anywhere in this response carries the plaintext or the
// hash.
func (s *Server) handleListAPITokens(w http.ResponseWriter, r *http.Request) {
	s.listAPITokensFor(w, r, principalFromRequest(r))
}

// listAPITokensFor is the list body GET /me/tokens and an admin's
// GET /people/{principal}/tokens share: one principal's tokens, exactly.
func (s *Server) listAPITokensFor(w http.ResponseWriter, r *http.Request, principal string) {
	ctx := r.Context()
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	// APITokensByPrincipalPager, not the plain Pager: the query is already
	// scoped WHERE principal=$1 (ListAPITokensByPrincipal), so an absent
	// implementation falls back safely to the full fetch + in-Go window.
	var pageFn func(store.Page) ([]types.APIToken, error)
	if pg, ok := s.cfg.Store.(store.APITokensByPrincipalPager); ok {
		pageFn = func(p store.Page) ([]types.APIToken, error) {
			return pg.ListAPITokensByPrincipalPage(ctx, principal, p)
		}
	}
	servePage(w, r, page, pageFn, func() ([]types.APIToken, error) {
		return s.cfg.Store.ListAPITokensByPrincipal(ctx, principal)
	})
}

// handleListAllAPITokens is GET /api/v1/tokens: every token in the deployment.
// securityOps (routes.go) — admin OR security_admin. Token inventory is
// authority over the verdict, not reach into a run, which is the line that puts
// a route on that tier; it names other humans, so it is not a member surface.
func (s *Server) handleListAllAPITokens(w http.ResponseWriter, r *http.Request) {
	mintedForOthers := r.URL.Query().Get("minted_for_others") == "true"
	withRevoked := r.URL.Query().Get("include_revoked") == "true"
	now := s.cfg.Now()
	var tokens []types.APIToken
	var err error
	lister, sqlFilter := s.cfg.Store.(store.APITokensMintedForOthersLister)
	if mintedForOthers && sqlFilter {
		tokens, err = lister.ListAPITokensMintedForOthers(r.Context(), withRevoked, now)
	} else {
		tokens, err = s.cfg.Store.ListAPITokens(r.Context())
	}
	if err != nil {
		writeServerError(w, r, "list api tokens", err)
		return
	}
	// ?minted_for_others=true is the inventory of tokens an admin created for
	// someone else (#1477): live ones whose minter is not their owner, or revoked
	// ones too with &include_revoked=true, so a finished move or claim stays
	// visible, as an expired one does. The route that created them is gone; they keep working until
	// revoked or expired. Each admin-minted row carries its disposition (#1508).
	if mintedForOthers {
		if !sqlFilter {
			tokens = slices.DeleteFunc(tokens, func(t types.APIToken) bool {
				finished := t.RevokedAt != nil || (t.ExpiresAt != nil && !t.ExpiresAt.After(now))
				return t.MintedBy == "" || t.MintedBy == t.Principal || (finished && !withRevoked)
			})
		}
		// The still-work view drops a token authentication refuses for its owner; include_revoked lists every
		// row, whoever owns it, and the row says so instead.
		if err := s.markOwnerRefusals(r.Context(), tokens, now); err != nil {
			writeServerError(w, r, "list api tokens", err)
			return
		}
		if !withRevoked {
			tokens = slices.DeleteFunc(tokens, func(t types.APIToken) bool { return t.OwnerRefused })
		}
		for i := range tokens {
			tokens[i].Token = ""
		}
	}
	if err := s.addTokenDispositions(r.Context(), tokens); err != nil {
		writeServerError(w, r, "list api tokens", err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

// markOwnerRefusals sets OwnerRefused on each live token (neither revoked nor expired) that apiTokenAuth
// refuses for its owner, by asking personTokenRefusal, the check verifyAPIToken itself runs, so the
// inventory never counts a token authentication refuses as one that still works. Each token is asked on
// its own: a revocation cutoff is measured against the token's own issue. A service identity's token is
// left unmarked: authentication checks it against the identity and its sponsor, not as a person's.
func (s *Server) markOwnerRefusals(ctx context.Context, tokens []types.APIToken, now time.Time) error {
	for i := range tokens {
		t := &tokens[i]
		if t.RevokedAt != nil || (t.ExpiresAt != nil && !t.ExpiresAt.After(now)) || isServicePrincipal(t.Principal) {
			continue
		}
		refusal, err := s.personTokenRefusal(ctx, *t, now)
		if err != nil {
			return err
		}
		t.OwnerRefused = refusal != personAccepted
	}
	return nil
}

// handleRevokeAPIToken is DELETE /api/v1/me/tokens/{id}: revoke one of the
// caller's OWN tokens. Scoped to their principal at the store, so another
// human's id answers the byte-identical 404 a nonexistent id does — no existence
// leak across principals.
func (s *Server) handleRevokeAPIToken(w http.ResponseWriter, r *http.Request) {
	s.revokeAPIToken(w, r, principalFromRequest(r))
}

// handleAdminRevokeAPIToken is DELETE /api/v1/tokens/{id}: revoke ANYONE's
// token. securityOps (routes.go) — admin OR security_admin, its twin above.
// A revocation only ever SUBTRACTS reach, which is why it sits on the security
// tier rather than the admin one, and it reaches a SUPER admin's tokens too
// (see handleRevokeSessions for that argument in full). This is the remediation
// path for the stamp
// ceiling migration 0045 documents — a demoted admin's outstanding tokens keep
// the role they were minted under until their owner's next login re-stamps it
// (store.RefreshAPITokenIdentity, fired from the same OnLogin hook that has
// refreshed SSH keys) or until they are revoked here. This route is
// the path that takes effect IMMEDIATELY, and the only one that helps for an
// owner who never signs in again — and for a token
// whose owner has left.
func (s *Server) handleAdminRevokeAPIToken(w http.ResponseWriter, r *http.Request) {
	s.revokeAPIToken(w, r, "")
}

// revokeAPIToken is the shared body of both revoke routes. An EMPTY principal is
// the admin lane (any token); a non-empty one scopes the update to that human's
// own rows. Already-revoked is ErrNotFound at the store, so a second call is a
// 404 and emits no second audit row for an act that did not happen.
func (s *Server) revokeAPIToken(w http.ResponseWriter, r *http.Request, principal string) {
	id, ok := parseIDParam(w, r, "id", "api token")
	if !ok {
		return
	}
	revoked, err := s.cfg.Store.RevokeAPIToken(r.Context(), id, principal, s.cfg.Now().UTC())
	if notFoundIf(w, err, "api token", reasonAPITokenNotFoundEntity) {
		return
	}
	if err != nil {
		writeServerError(w, r, "revoke api token", err)
		return
	}
	// principal names the token's OWNER, which is the whole point of the row on
	// the admin lane: the actor is the admin, the subject is someone else.
	detail := map[string]any{"principal": revoked.Principal, "name": revoked.Name, "minted_by": revoked.MintedBy}
	if revoked.Kind == types.APITokenKindCLIAccess && revoked.CLISessionID != nil {
		// Revoking a CLI access token ends its whole sign-in (store.RevokeAPIToken).
		detail["cli_session"], detail["session_ended"] = revoked.CLISessionID.String(), true
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"token.revoke", revoked.ID.String(), "success", mustJSON(detail)))
	w.WriteHeader(http.StatusNoContent)
}

// staleRoleSnapshotCount reports how many UNREVOKED wdn_ tokens still carry a
// role snapshot that a role-mapping edit naming `value` cannot reach.
//
// Why this exists. An api_token's role is stamped at mint (handleCreateAPIToken)
// and read verbatim on every request (apiTokenAuth) — that stamp can
// be security_admin. The stamp is BOUNDED-STALE, NOT FROZEN, and the ceiling is
// the owner's own next login: store.RefreshAPITokenIdentity re-stamps role AND
// the group snapshot together on every unrevoked token that principal holds,
// fired from the same OnLogin hook that has refreshed SSH keys (the SSH lane's
// bound is a TTL instead — sshgateway.go's sshRoleFresh against
// WARDYN_SSH_ROLE_TTL). What the login hook cannot bound at all is a human who
// is demoted and never signs in again. That is why this count, and the revoke
// beside it, exist.
//
// What it is not: it is not a TTL. It is the INFORMATIONAL half — how many
// mint-time snapshots name this value at all, elevated or not — and it revokes
// nothing itself. The acting half is revokeDemotedRoleSnapshots below, which
// the owner adjudication requires: a demotion must be effective
// IMMEDIATELY, not merely announced and not deferred to whenever the demoted
// human happens to sign in next. Counting alone is not the remedy
// — the login refresh is a real bound, but it
// is the owner's schedule, not the operator's, and it never arrives for someone
// who has left.
//
// The self-DoS risk is answered by SCOPE, not by inaction: the
// revoke fires only when the edit actually takes a tier away from the edited
// value, and then only for snapshots that lose one, so an ordinary member CI
// credential naming the same group is never touched. See
// revokeDemotedRoleSnapshots.
//
// The match is the snapshot's own vocabulary. api_tokens carries the principal,
// the email and the login-time GROUP snapshot (migration 0045 + the groups
// column), and a role-mapping value is a group/App-Role key or — where the org
// opted in — an email. Both are canonicalized lowercase at their write
// boundaries (canonicalRoleMapValue, types.CanonicalGroupSubject), so groups
// compare exactly and the email compares case-insensitively, exactly as
// IsSessionRevoked's email arm does.
//
// Best effort by contract: a store failure returns the error for the caller to
// log, never to fail the write with — the mapping edit is already durable by the
// time this runs, and refusing it afterwards would be a lie about what happened.
func (s *Server) staleRoleSnapshotCount(ctx context.Context, value string) (int, error) {
	if s.cfg.Store == nil || value == "" {
		return 0, nil
	}
	toks, err := s.cfg.Store.ListAPITokens(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range toks {
		if t.RevokedAt != nil {
			continue
		}
		if apiTokenNamesValue(t, value) {
			n++
		}
	}
	return n, nil
}

// apiTokenNamesValue reports whether a role-mapping value names this token's
// holder: by principal, by email (case-insensitively) or by a group in the
// token's snapshot.
func apiTokenNamesValue(t types.APIToken, value string) bool {
	return t.Principal == value || (t.Email != "" && strings.EqualFold(t.Email, value)) || slices.Contains(t.Groups, value)
}

// apiTokenSnapshotAnswerable reports whether a token's login-time GROUP snapshot
// can be re-derived from at all. NULL groups_truncated reads as TRUNCATED, the
// same rule apiTokenAuth applies: a pre-0.7 row's completeness was never
// recorded, so "no groups" and "the groups we kept" are indistinguishable.
func apiTokenSnapshotAnswerable(t types.APIToken) bool {
	return t.Groups != nil && t.GroupsTruncated != nil && !*t.GroupsTruncated
}

// roleSnapshotCtx is the minimal context the two tier predicates read: a
// verified human (so neither takes its shared-credential arm) carrying exactly
// this role.
func roleSnapshotCtx(role string) context.Context {
	return withOIDCRole(withOIDCHuman(context.Background(), "role-snapshot"), role)
}

// roleSnapshotDrops reports whether re-deriving a human's role as `derived`
// takes authority AWAY from a frozen snapshot that says `stamped`.
//
// The tiers are asked, NEVER RE-DERIVED. This builds the context each predicate
// reads and calls s.isOperator / s.isSecurityOperator themselves, because
// http.go states that a predicate there is the tier's ONLY definition and
// nothing in this package may re-derive one from a role comparison of its own.
//
// Both are asked because the tiers do not nest — RoleSecurityAdmin is beside
// RoleAdmin, not below it. security_admin ⇒ admin takes nothing away (a super
// admin is a security admin too); admin ⇒ security_admin takes away the run
// reach an admin stamp carries and IS a drop. A ladder would get exactly one of
// those two backwards.
func (s *Server) roleSnapshotDrops(stamped, derived string) bool {
	was, now := roleSnapshotCtx(stamped), roleSnapshotCtx(derived)
	return (s.isOperator(was) && !s.isOperator(now)) ||
		(s.isSecurityOperator(was) && !s.isSecurityOperator(now))
}

// revokeDemotedRoleSnapshots makes a role-mapping demotion EFFECTIVE: it
// revokes the outstanding wdn_ tokens of every principal whose derived role
// this edit takes a tier away from. Returns how many rows it revoked.
//
// Why it revokes at all (owner adjudication). An api_token's role is
// stamped at mint and read verbatim on every request until something re-stamps
// it, and the only thing that does is the owner's own next login
// (store.RefreshAPITokenIdentity). So removing someone's admin through the People
// screen took effect on THEIR schedule — and never at all for someone who has
// left, which is the case a demotion is most often about. "Removing admin
// removes admin" is the contract; a bound that waits for the demoted human to
// come back is not it, and neither is a count in an audit row.
//
// Two scopes keep the blast radius at the demotion, which is what makes this
// safe where a blanket sweep would not be:
//
//  1. The edit itself must take a tier away. before/after are the real merged
//     derivations for the edited value (PreviewRoleAgainst over the same
//     candidate row set the posture-flip guard uses), so a promotion, a
//     no-op re-save, and a delete of a row the chart still grants revoke
//     nothing.
//  2. This edit must be what takes it. Each live token is re-derived from its
//     OWN login-time claims TWICE — against the pre-edit rows and the post-edit
//     rows — so a snapshot the edit does not move is left alone even if it is
//     stale for some other reason. An admin-stamped token naming a different
//     group is untouched.
//  3. The stamp must still carry what was lost. A member-stamped CI credential
//     that names the demoted group keeps working: member ⇒ member drops
//     nothing, so there is nothing stale to revoke.
//
// An unanswerable snapshot fails closed: a token whose group snapshot is nil
// or PARTIAL cannot be re-derived, so it cannot be shown to have kept its
// tier. Elevated stamps in that state are revoked; member stamps are not,
// since there is nothing for them to lose. A bare slices.Contains(t.Groups,
// value) test would undercount for exactly this reason.
//
// A TYPE CHANGE revokes too (user-types design §7, owner decision D8): a token
// never runs under a type its holder no longer has. When the edit changes the
// type the value derives, every live token still stamped with the OLD type is
// revoked if it names the value (principal, email or group) or if its group
// snapshot is unanswerable — a token that cannot prove it does not derive
// from the value is treated as if it does. When the old type is standard (the
// first type assignment to a value), that arm reaches every Standard-user token
// minted before 0.7 whose holder has not signed in since, whoever holds it. A
// token carrying any other type is not this edit's business. A type change made in the chart has no
// before/after edit and reaches a token only at its holder's next sign-in
// (THREAT-MODEL #38).
//
// The mapping edit is already durable when this runs, so a store failure is
// logged at WARN and returned beside the count actually revoked — never turned
// into a 500 that would misdescribe what happened, and never reported as a
// quiet zero (#622): the caller says in the audit row and the response that
// the change has not reached the outstanding tokens.
func (s *Server) revokeDemotedRoleSnapshots(r *http.Request, value string, before, after []oidc.RoleMapping, userTypes []types.UserType) (int, error) {
	ctx := r.Context()
	actorCtx := withRequestActor(r)
	if s.cfg.Store == nil || s.cfg.OIDC == nil || value == "" {
		return 0, nil
	}
	was := s.cfg.OIDC.PreviewRoleAgainst(before, userTypes, nil, []string{value}, "")
	now := s.cfg.OIDC.PreviewRoleAgainst(after, userTypes, nil, []string{value}, "")
	demoted := s.roleSnapshotDrops(was.Role, now.Role)
	// A value that derived no type before the edit (a refused sign-in) has no
	// old type for a token to carry.
	retyped := was.UserType != "" && was.UserType != now.UserType
	if !demoted && !retyped {
		return 0, nil
	}
	toks, err := s.cfg.Store.ListAPITokens(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: could not list api tokens to revoke a demoted or re-typed role snapshot; the change is NOT yet effective for outstanding tokens",
			"value", value, "error", err)
		return 0, err
	}
	var principals []string
	for _, t := range toks {
		if t.RevokedAt != nil {
			continue
		}
		if !(demoted && s.tokenLosesTier(t, before, after, userTypes)) &&
			!(retyped && t.UserType == was.UserType && (!apiTokenSnapshotAnswerable(t) || apiTokenNamesValue(t, value))) {
			continue
		}
		if !slices.Contains(principals, t.Principal) {
			principals = append(principals, t.Principal)
		}
	}
	revoked := 0
	var failed error
	for _, p := range principals {
		n, rerr := s.revokeAPITokensFor(actorCtx, p)
		revoked += n
		if rerr != nil {
			slog.WarnContext(ctx, "api: could not revoke every api token of a demoted or re-typed principal",
				"principal", p, "value", value, "revoked", n, "error", rerr)
			failed = errors.Join(failed, rerr)
		}
	}
	if revoked > 0 {
		slog.WarnContext(ctx, "api: role mapping demoted or re-typed a value; the affected principals' api tokens were revoked",
			"value", value, "was", was.Role, "now", now.Role, "was_user_type", was.UserType, "now_user_type", now.UserType,
			"tokens_revoked", revoked, "principals", len(principals))
	}
	return revoked, failed
}

// tokenLosesTier reports whether the edit from before to after takes a tier
// away from this token's stamp: re-derived from its own snapshot when that
// snapshot is answerable, and assumed demoted to user when it is not.
func (s *Server) tokenLosesTier(t types.APIToken, before, after []oidc.RoleMapping, userTypes []types.UserType) bool {
	if !apiTokenSnapshotAnswerable(t) {
		return s.roleSnapshotDrops(t.Role, oidc.RoleUser)
	}
	wasT := s.cfg.OIDC.PreviewRoleAgainst(before, userTypes, nil, t.Groups, t.Email).Role
	nowT := s.cfg.OIDC.PreviewRoleAgainst(after, userTypes, nil, t.Groups, t.Email).Role
	return s.roleSnapshotDrops(wasT, nowT) && s.roleSnapshotDrops(t.Role, nowT)
}

// roleSnapshotWarnNote / roleSnapshotWarnRemedy are the operator-facing halves
// of the role-mapping WARN, kept as named constants because they are a CLAIM
// about system behaviour that must stay accurate.
//
// A token's role is bounded-stale, not frozen: the token lane has the same
// login hook the key lane has since migration 0046 (store.RefreshAPITokenIdentity,
// which re-stamps role and the group snapshot together), and the demotion
// path itself revokes what it demotes. An operator acting on a stale remedy
// line either does unnecessary work or assumes a bound that is not there, so
// the two strings say exactly the three things that are true at once: what
// this edit already did, what the owner's next login will do, and when the
// human still has to reach for the lever.
const (
	roleSnapshotWarnNote = "counted BEFORE this edit acted; the snapshots this edit demotes or re-types were revoked with it (see the revoke line), and the rest keep a role and type this edit did not change"

	roleSnapshotWarnRemedy = "nothing further is needed for the principals this edit demoted or re-typed — they were revoked. For the rest, the owner's next sign-in re-stamps the " +
		"role and user type on every unrevoked token they hold (store.RefreshAPITokenIdentity, the same OnLogin hook that has refreshed SSH keys since 0.6); POST " +
		"/api/v1/sessions/revoke {\"sub\":\"<principal>\"} or DELETE /api/v1/tokens/{id} is the lever when a change has to take effect immediately or " +
		"the owner will not sign in again"
)

// noteStaleRoleSnapshots counts the mint-time token snapshots a role-mapping write
// does not reach and says so at WARN, naming the lever. Returns the count for
// the handler to publish; 0 on any failure, which is the quiet direction — a
// count this could not take must not read as "none outstanding" in the audit
// row, so the error is logged where an operator sees it.
func (s *Server) noteStaleRoleSnapshots(ctx context.Context, value, what string) int {
	n, err := s.staleRoleSnapshotCount(ctx, value)
	if err != nil {
		slog.WarnContext(ctx, "api: could not count api tokens carrying a frozen role snapshot for this mapping",
			"value", value, "error", err)
		return 0
	}
	if n > 0 {
		slog.WarnContext(ctx, "api: role mapping changed; outstanding api tokens carry a role stamped at mint",
			"value", value, "change", what, "tokens", n,
			"note", roleSnapshotWarnNote, "remedy", roleSnapshotWarnRemedy)
	}
	return n
}
