// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Service identities (#1508), the authentication half: a wdn_ token whose principal is "service:<name>"
// authenticates here instead of as a person. The identity is read on every request, so suspending or
// retiring it, or changing its sponsor, ends its tokens at once; so does the sponsor's session state.
// The service is published at member reach on a fixed route allow-list, and it is never an operator.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The auth.fail reasons of a service token refused at the door: its identity is missing, suspended or
// retired or the token predates the sponsor, or its sponsor's session is not live.
const (
	authFailedServiceIdentityInactive = "service_identity_inactive"
	authFailedServiceSponsorInactive  = "service_sponsor_inactive"
)

// serviceIdentityCtxKey carries the service identity that authenticated the request and the sponsor it speaks for.
type serviceIdentityCtxKey struct{}

type serviceIdentityCtx struct {
	// sponsor is the person the request speaks for: the sponsor its token was made under.
	name, sponsor string
	// since is the sponsor_since of the row the request's token was admitted against. It is zero on a
	// context rebuilt for a queued launch, whose start checks the identity itself (queueOwnerLive).
	since time.Time
	// sponsorSince is when sponsor began holding the sponsorship the token was made under; zero, like since,
	// on a context rebuilt for a queued launch.
	sponsorSince time.Time
	// controller is set when the request's token was admitted for an identity controller (withServiceAdmitted).
	controller bool
	// requester and requesterSince are the sponsorship through which the person who asked for a launch reached the
	// service (withServiceRequester); empty when they reached it on their own standing.
	requester      string
	requesterSince time.Time
}

// withServiceIdentity marks ctx as a request made by service identity name, speaking for sponsor. The
// sponsor rides audit.WithSponsor too, so the recorder chain stamps data.sponsor on every row.
func withServiceIdentity(ctx context.Context, name, sponsor string) context.Context {
	return withServiceAdmitted(ctx, types.ServiceIdentity{Name: name}, sponsor, time.Time{})
}

// withServiceAdmitted is withServiceIdentity for a request whose token was admitted against si, the
// identity's live row, speaking for sponsor, who has held a sponsorship of si since sponsorSince. It also
// keeps si's sponsor_since, which the request's own writes are held to (ownerGuard), so one that reaches the
// store after a suspension, retirement, sponsor change or the end of sponsor's sponsorship is refused.
func withServiceAdmitted(ctx context.Context, si types.ServiceIdentity, sponsor string, sponsorSince time.Time) context.Context {
	ctx = context.WithValue(ctx, serviceIdentityCtxKey{}, serviceIdentityCtx{name: si.Name, sponsor: sponsor, since: si.SponsorSince,
		sponsorSince: sponsorSince, controller: si.Controller})
	return audit.WithSponsor(ctx, sponsor)
}

// withServiceRequester adds by, the sponsorship through which the person who asked reached the service, to ctx, a
// service launch's (withServiceAdmitted): the launch's writes are held to it as well (ownerGuard). A zero by adds
// nothing.
func withServiceRequester(ctx context.Context, by store.ServiceRequester) context.Context {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	if !ok || by.Person == "" {
		return ctx
	}
	v.requester, v.requesterSince = by.Person, by.Since
	return context.WithValue(ctx, serviceIdentityCtxKey{}, v)
}

// serviceRequesterFromContext reports the sponsorship withServiceRequester added to ctx, when it did.
func serviceRequesterFromContext(ctx context.Context) (person string, since time.Time, ok bool) {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	return v.requester, v.requesterSince, ok && v.requester != ""
}

// serviceSponsorshipFromContext reports the sponsor ctx's service request speaks for and since when they have held
// that sponsorship, when its token was admitted. A context rebuilt for a queued launch carries none.
func serviceSponsorshipFromContext(ctx context.Context) (sponsor string, since time.Time, ok bool) {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	return v.sponsor, v.sponsorSince, ok && !v.sponsorSince.IsZero()
}

// serviceAdmittedFromContext reports the service identity ctx's request was admitted as and the
// sponsor_since its token was admitted against, when it was (serviceTokenAuth).
func serviceAdmittedFromContext(ctx context.Context) (name string, since time.Time, ok bool) {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	return v.name, v.since, ok && !v.since.IsZero()
}

// serviceControllerFromContext reports whether ctx's request was admitted for an identity controller.
func serviceControllerFromContext(ctx context.Context) bool {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	return ok && v.controller
}

// serviceIdentityFromContext reports the service identity ctx's request was made by, and the sponsor it speaks
// for, when it was.
func serviceIdentityFromContext(ctx context.Context) (name, sponsor string, ok bool) {
	v, ok := ctx.Value(serviceIdentityCtxKey{}).(serviceIdentityCtx)
	return v.name, v.sponsor, ok
}

// serviceActorType is the audit actor type of a service request. It is types.ActorService; the design's
// fallback form (D8) records the same actor as types.ActorSystem, and every decision about a service keys
// on serviceIdentityFromContext, never on this value, so both forms behave the same. Tests set the fallback.
var serviceActorType = types.ActorService

// serviceAllowed is the whole of what a service identity's token may reach, keyed as chi reports a
// matched route: "METHOD pattern". Anything not here, including any route added later, answers 403
// service_scope. Absent on purpose: attach, approvals, secrets, tokens, SSH keys, invitations, runner
// claims and every admin route but POST /base-images. The four read routes, three reads (audit, presets, workspaces), answer only what the service
// may already launch with: its own runs' audit, the presets open to its type, the workspaces it may launch.
// The workspace detail and the audit export stay off.
var serviceAllowed = map[string]bool{
	"GET /api/v1/audit":                              true,
	"GET /api/v1/presets":                            true,
	"GET /api/v1/presets/{name}":                     true,
	"GET /api/v1/workspaces":                         true,
	"POST /api/v1/runs":                              true,
	"POST /api/v1/runs/preflight":                    true,
	"POST /api/v1/run-inputs":                        true,
	"DELETE /api/v1/run-inputs/{id}":                 true,
	"GET /api/v1/runs":                               true,
	"GET /api/v1/runs/{id}":                          true,
	"GET /api/v1/runs/{id}/events":                   true,
	"GET /api/v1/runs/{id}/output":                   true,
	"GET /api/v1/runs/{id}/output/stream":            true,
	"PATCH /api/v1/runs/{id}":                        true,
	"POST /api/v1/runs/{id}/kill":                    true,
	"GET /api/v1/me":                                 true,
	"GET /api/v1/setup/status":                       true,
	"PUT /api/v1/model-providers/{id}/credential":    true,
	"DELETE /api/v1/model-providers/{id}/credential": true,
	// Its own workloads (workloads.go): a workload is the same POST /runs under the service, kept by name.
	"PUT /api/v1/workloads/{name}":          true,
	"GET /api/v1/workloads":                 true,
	"GET /api/v1/workloads/{name}":          true,
	"DELETE /api/v1/workloads/{name}":       true,
	"POST /api/v1/workloads/{name}/restart": true,
	"POST /api/v1/workloads/{name}/preview": true,
	// Its own workloads' policy pins (workload_policy_pin.go): a pipeline pins the policy it evaluated.
	"PUT /api/v1/workloads/{name}/policy-pin":    true,
	"DELETE /api/v1/workloads/{name}/policy-pin": true,
	// Normalising a document for `wardyn diff` and `apply --dry-run` (template_import.go). Safe for a service:
	// the door only parses and normalises the text it is sent, so it stores nothing, grants nothing and reads
	// no policy, secret, grant, workload or person. The answer is that text, normalised, and the caller's
	// own body cap (maxTemplateImportBody) is the only limit, as for a person.
	"POST /api/v1/templates/import": true,
	// A prewrapped image under the identity's own prefix only (base_images_service.go). servicePrewrappedDoor sends a
	// service's call to handleServiceRegisterPrewrapped ahead of the security tier's gate, so handleCreateBaseImage
	// never serves one. GET /base-images, "Check again" and delete stay off.
	"POST /api/v1/base-images": true,
}

// controllerAllowed is the whole of what an identity controller's token may reach: its own reach, and the
// suspend, resume and retire of a service identity (identityControlDoor serves the last two). Anything else,
// including any route added later, answers 403 service_scope.
var controllerAllowed = map[string]bool{
	"GET /api/v1/me": true,
	"PATCH /api/v1/service-identities/{name}":  true,
	"DELETE /api/v1/service-identities/{name}": true,
}

// serviceScopeRefusal is the 403 body a service identity's token gets on any other route.
const serviceScopeRefusal = "A service identity cannot reach this action"

// verifyServiceToken is verifyAPIToken's check of a token whose principal is a service identity's: the
// identity's live record and the session of the sponsor the token was made under, who must still hold that
// sponsorship. A refusal is tokenRefused with its auth.fail reason on
// the returned request, so every refusal is the one 401 of an unknown token (no oracle for which check
// failed); a store failure is a written 503.
func (s *Server) verifyServiceToken(w http.ResponseWriter, r *http.Request, t types.APIToken) (*types.ServiceIdentity, *http.Request, tokenVerdict) {
	ctx := r.Context()
	reject := func(reason string) (*types.ServiceIdentity, *http.Request, tokenVerdict) {
		return nil, r.WithContext(oidc.WithSessionRejected(ctx, reason)), tokenRefused
	}
	unavailable := func(what string, err error) (*types.ServiceIdentity, *http.Request, tokenVerdict) {
		slog.ErrorContext(ctx, "api: "+what+" lookup failed; this service token could not be authenticated", "error", err, "path", r.URL.Path)
		s.metrics.authStoreErrorInc()
		writeErrorReason(w, http.StatusServiceUnavailable, reasonTokenLookupUnavailable, "api token lookup failed")
		return nil, r, tokenAnswered
	}
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok {
		return reject(authFailedServiceIdentityInactive)
	}
	si, err := ss.GetServiceIdentity(ctx, strings.TrimPrefix(t.Principal, types.ServicePrincipalPrefix))
	if errors.Is(err, store.ErrNotFound) {
		return reject(authFailedServiceIdentityInactive)
	}
	if err != nil {
		return unavailable("service identity", err)
	}
	// A token at or before sponsor_since, or before its sponsor's own sponsorship began, is not a credential: a
	// mint whose row committed after a sponsor change's revoke snapshot still never authenticates, the cutoff
	// rule apiTokenAuth applies to a session. A token whose sponsor no longer holds the sponsorship it was made
	// under is not one either.
	p, since := si.TokenSponsorship(t)
	if !si.Usable() || !t.CreatedAt.After(si.SponsorSince) || !t.CreatedAt.After(since) || !si.HoldsSponsorship(p, since) {
		return reject(authFailedServiceIdentityInactive)
	}
	// The token's sponsor's session state, read on every request (epoch -1: a session-only cut leaves a token
	// working, as for the sponsor's own). A deployment with no revocation store has no sponsor to ask:
	// fail closed.
	if s.cfg.SessionRevocations == nil {
		return reject(authFailedServiceSponsorInactive)
	}
	status, rerr := oidc.CheckSession(ctx, s.cfg.SessionRevocations, p, "", oidc.Issue{At: t.CreatedAt, Seq: t.RevSeq}, -1)
	if rerr != nil {
		return unavailable("session-revocation", rerr)
	}
	if status != oidc.SessionLive {
		return reject(authFailedServiceSponsorInactive)
	}
	return &si, r, tokenVerified
}

// serviceTokenAuth serves a request whose service token verifyAPIToken accepted, with si the identity's
// live record: published at member reach, on serviceAllowed only.
func (s *Server) serviceTokenAuth(w http.ResponseWriter, r *http.Request, t types.APIToken, si types.ServiceIdentity, next http.Handler) {
	// Role and type come from the live identity on every request, not a sign-in stamp, so refuseStaleRoleStamp
	// has nothing to compare. Member reach, no groups, a complete (empty) snapshot. The token's revocation
	// sequence rides the request as an API token's does, so a queued launch, an event stream or a terminal
	// this request opens is ordered against the sponsor's cuts by that sequence and not by two clocks.
	ctx := oidc.WithRevocationSeq(withHumanIdentity(r.Context(), t.Principal, "", oidc.RoleUser, si.UserType, []string{}, false), t.Principal, t.RevSeq)
	sponsor, since := si.TokenSponsorship(t)
	r = r.WithContext(withServiceTokenExpiry(withAPITokenID(withServiceAdmitted(ctx, si, sponsor, since), t.ID), t.ExpiresAt))
	allowed := serviceAllowed
	if si.Controller {
		allowed = controllerAllowed
	}
	if rctx := chi.RouteContext(r.Context()); rctx == nil || !allowed[r.Method+" "+rctx.RoutePattern()] {
		s.refuseServiceScope(w, r)
		return
	}
	if t.Kind == types.APITokenKindAPIRuns {
		var ok bool
		if r, ok = s.apiRunsTokenScope(w, r, t); !ok {
			return
		}
	}
	next.ServeHTTP(w, r)
}

// refuseServiceScope answers a route a service token may not reach: the 403 service_scope, recorded.
func (s *Server) refuseServiceScope(w http.ResponseWriter, r *http.Request) {
	d := authz.Deny(authz.ReasonServiceScope, r.URL.Path, serviceScopeRefusal)
	writeErrorReason(w, d.Status, string(d.Reason), d.Sentence)
	s.recordRefusal(r.Context(), r, d)
}

// serviceTokenExpiryCtxKey carries the expiry of the service token that authenticated the request
// (serviceTokenAuth). Only GET /me's service block reads it, so a token's bearer learns its own expiry
// and nothing else does.
type serviceTokenExpiryCtxKey struct{}

// withServiceTokenExpiry records exp, the service token's expiry, on ctx; nil records nothing.
func withServiceTokenExpiry(ctx context.Context, exp *time.Time) context.Context {
	if exp == nil {
		return ctx
	}
	return context.WithValue(ctx, serviceTokenExpiryCtxKey{}, exp.UTC())
}

// serviceTokenExpiryFromContext is the expiry withServiceTokenExpiry recorded, nil when none was.
func serviceTokenExpiryFromContext(ctx context.Context) *time.Time {
	if exp, ok := ctx.Value(serviceTokenExpiryCtxKey{}).(time.Time); ok {
		return &exp
	}
	return nil
}

// isServicePrincipal reports whether p is spelled as a service identity's principal.
func isServicePrincipal(p string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(p)), types.ServicePrincipalPrefix)
}

// requestSponsor is the sponsor claim of a run created by this request: the sponsor the service identity's
// request speaks for (the one its token was made under), else creator itself.
func requestSponsor(ctx context.Context, creator string) string {
	if _, sponsor, ok := serviceIdentityFromContext(ctx); ok {
		return sponsor
	}
	return creator
}

// errServiceRetired is liveRunSponsor's refusal for a run of a retired service identity: it stops renewing and
// cannot be revived, as the identity's tokens and credentials are gone.
var errServiceRetired = errors.New("the service identity is retired")

// errServiceSuspended is liveRunSponsor's refusal for a run of a suspended service identity. A suspend ends the
// identity's runs; this holds a mint that lands before the kill does, or after a kill that failed.
var errServiceSuspended = errors.New("the service identity is suspended")

// errServiceHandedOver is liveRunSponsor's refusal for a run that started before its service identity's current
// sponsor took over: the run belongs to the outgoing sponsorship and mints nothing under the incoming one.
var errServiceHandedOver = errors.New("the service identity has a new sponsor since the run started")

// liveRunSponsor is the sponsor a re-minted identity of run carries, read from its service identity's row: the
// run's author while they still sponsor the identity, else its sponsor (serviceRunSponsor); the creator itself for
// a person. It refuses a service run whose identity is retired (errServiceRetired) or suspended
// (errServiceSuspended), as the gateway identity mint does (gatewayMintPerson), and one created before the
// identity's current sponsor_since (errServiceHandedOver), the test a resume makes too (runStillSponsored). A suspend or a hand-over ends the identity's runs; this holds a mint that lands before
// the kill does, so no run started before a hand-over gets a token under the new sponsor, suspended or not.
// The sponsor it returns is the one the last standing read confirmed, and the refusal is judged on the identity
// that read came from.
func (s *Server) liveRunSponsor(ctx context.Context, run types.AgentRun) (string, error) {
	name, isService := strings.CutPrefix(run.CreatedBy, types.ServicePrincipalPrefix)
	if !isService {
		return run.CreatedBy, nil
	}
	si, err := s.serviceRecord(ctx, name)
	sponsor, still := "", false
	if err == nil && si.Usable() {
		si, sponsor, still, err = s.runStillSponsored(ctx, si, run)
	}
	switch {
	case err != nil:
		return "", err
	case si.RetiredAt != nil:
		return "", errServiceRetired
	case si.SuspendedAt != nil:
		return "", errServiceSuspended
	case !still:
		return "", errServiceHandedOver
	}
	return sponsor, nil
}

// serviceRunSponsor is the sponsor a run of si authored by author speaks for: author while they hold a current
// sponsorship of si, else si's sponsor, as when author was removed or the run has none recorded.
func serviceRunSponsor(si types.ServiceIdentity, author string) string {
	if _, ok := si.SponsorshipOf(author); ok {
		return author
	}
	return si.Sponsor
}

// runStillSponsored is whether the service identity si still has the sponsorship run was created under: it was
// not handed over since and the run's sponsor (serviceRunSponsor) still sponsors it, whenever they became one
// (ServiceSponsorStanding, identity mode), so promoting a co-sponsor ends no run. An identity that is gone is not.
// The standing check reads the identity again, so a co-sponsor removal or a promotion that commits after si was
// read can move the run to another sponsor in between: on a "no", it reads the identity once more and asks again
// for the sponsor that read names. It returns the identity as last read and the sponsor the last standing check
// confirmed. si came from serviceRecord, so the store is a ServiceIdentityStore.
func (s *Server) runStillSponsored(ctx context.Context, si types.ServiceIdentity, run types.AgentRun) (types.ServiceIdentity, string, bool, error) {
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok {
		return si, "", false, errors.New("service identities require the Postgres store backend")
	}
	sponsor := serviceRunSponsor(si, run.HumanAuthor)
	still, err := ss.ServiceSponsorStanding(ctx, si.Name, sponsor, run.CreatedAt, false)
	if err == nil && !still {
		var again types.ServiceIdentity
		if again, err = ss.GetServiceIdentity(ctx, si.Name); err == nil {
			si, sponsor = again, serviceRunSponsor(again, run.HumanAuthor)
			still, err = ss.ServiceSponsorStanding(ctx, si.Name, sponsor, run.CreatedAt, false)
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		return si, "", false, nil
	}
	if err != nil || !still {
		return si, "", false, err
	}
	return si, sponsor, true, nil
}

// serviceRunRefusal is the refusal's audit reason and message for a liveRunSponsor error that refuses the mint
// (a retired or suspended identity, or a hand-over since the run started); refused is false for any other error.
func serviceRunRefusal(err error) (audit, msg string, refused bool) {
	switch {
	case errors.Is(err, errServiceRetired):
		return "service_identity_retired", "the service identity that started this run is retired", true
	case errors.Is(err, errServiceSuspended):
		return "service_identity_suspended", "the service identity that started this run is suspended", true
	case errors.Is(err, errServiceHandedOver):
		return "service_sponsor_changed", "the service identity that started this run has a new sponsor", true
	}
	return "", "", false
}

func (s *Server) serviceRecord(ctx context.Context, name string) (types.ServiceIdentity, error) {
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok {
		return types.ServiceIdentity{}, errors.New("service identities require the Postgres store backend")
	}
	return ss.GetServiceIdentity(ctx, name)
}

// errRunAuthorUnrecorded is runAuthoredBy's answer for a service identity's run with no recorded human
// author (one created before agent_runs.human_author): no decider can be shown not to be its author.
var errRunAuthorUnrecorded = errors.New("the run has no recorded human author")

// runAuthoredBy reports whether principal is the author of run for the second-human rule: its creator, or,
// for a service identity's run, any person sponsoring that service now (retired or not) or the sponsor
// recorded when the run was created, so neither launching through a service nor a later sponsor change
// makes that person a second human. A service whose sponsor cannot be read is an error, and a service run
// with no recorded author is errRunAuthorUnrecorded; the callers treat both as a refusal.
func (s *Server) runAuthoredBy(ctx context.Context, run types.AgentRun, principal string) (bool, error) {
	if run.CreatedBy == "" {
		return false, nil
	}
	if run.CreatedBy == principal {
		return true, nil
	}
	name, isService := strings.CutPrefix(run.CreatedBy, types.ServicePrincipalPrefix)
	if !isService {
		return false, nil
	}
	si, err := s.serviceRecord(ctx, name)
	if err != nil {
		return false, err
	}
	if _, sponsors := si.SponsorshipOf(principal); sponsors || run.HumanAuthor == principal {
		return true, nil
	}
	if run.HumanAuthor == "" {
		return false, errRunAuthorUnrecorded
	}
	return false, nil
}

// rateLimitedActor reports who a per-person limiter counts the request against, and whether it counts it
// at all: a person, and a service identity (its name is its bucket); never the admin token or a device,
// which are shared actors.
func rateLimitedActor(r *http.Request) (who string, limited bool) {
	t, who := actorFromRequest(r)
	if _, _, ok := serviceIdentityFromContext(r.Context()); ok {
		return who, true
	}
	return who, t == types.ActorHuman
}

// serviceEndedSince reports whether a service identity's open stream must end: the identity is gone,
// suspended or retired, its sponsor changed since openedAt, or the sponsor's session is not live. An
// unanswerable check ends it too; the reconnect re-authenticates.
func (s *Server) serviceEndedSince(r *http.Request, name, sponsor string, openedAt time.Time) bool {
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok {
		return true
	}
	// The store compares openedAt on the database clock sponsor_since is written on.
	if still, err := ss.ServiceStillSponsored(r.Context(), name, sponsor, openedAt); err != nil || !still {
		return true
	}
	if s.cfg.SessionRevocations == nil {
		return true
	}
	// The sequence is the one the service token recorded against its sponsor's cuts (serviceTokenAuth); a
	// token from before the sequence existed carries none and is compared on openedAt alone.
	issue := oidc.Issue{At: openedAt, Seq: oidc.RevocationSeqFor(r.Context(), types.ServicePrincipalPrefix+name)}
	status, err := oidc.CheckSession(r.Context(), s.cfg.SessionRevocations, sponsor, "", issue, -1)
	return err != nil || status != oidc.SessionLive
}
