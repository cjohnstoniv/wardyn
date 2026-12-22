// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Service identities (#1508), the record and the routes: an admin creates a named, sponsored non-human
// principal "service:<name>", and only its sponsor, signed in, mints its tokens. The tokens are ordinary
// api_tokens rows (service_identity_auth.go authenticates them); the sponsor can read and kill nothing
// here that the allow-list does not already give the service itself.
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const (
	// serviceTokenMaxTTL is the default and the most a service token's lifetime can be; the deployment's
	// own cap (WARDYN_API_TOKEN_MAX_TTL) applies when it is lower, unless WARDYN_SERVICE_TOKEN_MAX_TTL
	// is set, which then caps the service door's tokens in its place.
	serviceTokenMaxTTL = 90 * 24 * time.Hour
	// MaxServiceTokenTTL is serviceTokenMaxTTL for boot, which refuses a WARDYN_SERVICE_TOKEN_MAX_TTL above it.
	MaxServiceTokenTTL = serviceTokenMaxTTL
	// serviceDescriptionMaxLen is the description cap, in characters, as the table's check.
	serviceDescriptionMaxLen = 200
)

var serviceNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,62}$`)

// serviceNotFoundMsg is the one body a missing name and another person's identity answer with.
const serviceNotFoundMsg = "Service identity not found"

// mountServiceIdentityRoutes registers the service identity family: create, suspend, retire and the co-sponsor
// routes on the security tier, and the sponsor's own half beside /me/tokens. PATCH and DELETE of an identity sit
// on r behind identityControlDoor and then the security tier's own gate: an identity controller's call is answered
// by the door, before that gate, and everyone else's reaches it unchanged.
func (s *Server) mountServiceIdentityRoutes(r chi.Router, securityOps chi.Router) {
	securityOps.Post("/service-identities", s.handleCreateServiceIdentity)
	securityOps.Get("/service-identities", s.handleListServiceIdentities)
	securityOps.Get("/service-identities/{name}", s.handleGetServiceIdentity)
	securityOps.Post("/service-identities/{name}/sponsors", s.handleAddServiceSponsor)
	securityOps.Delete("/service-identities/{name}/sponsors/{principal}", s.handleRemoveServiceSponsor)
	r.With(s.identityControlDoor, s.requireSecurityOperator).Patch("/service-identities/{name}", s.handleUpdateServiceIdentity)
	r.With(s.identityControlDoor, s.requireSecurityOperator).Delete("/service-identities/{name}", s.handleRetireServiceIdentity)
	r.Get("/me/service-identities", s.handleListMyServiceIdentities)
	r.Post("/me/service-identities/{name}/tokens", s.handleMintServiceToken)
	r.Get("/me/service-identities/{name}/tokens", s.handleListServiceTokens)
	r.Delete("/me/service-identities/{name}/tokens/{id}", s.handleRevokeServiceToken)
}

// serviceStoreOr409 is the store behind the family, after the local-mode refusal: service identities need
// SSO because their sponsor is a bound person, and local mode has none. 501 on a store without them.
func (s *Server) serviceStoreOr409(w http.ResponseWriter) (store.ServiceIdentityStore, bool) {
	if s.cfg.LocalMode {
		writeErrorReason(w, http.StatusConflict, reasonNeedsSSO, "service identities need single sign-on: local mode has no person to sponsor one")
		return nil, false
	}
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonPeopleStoreUnavailable, "service identities require the Postgres store backend")
	}
	return ss, ok
}

// withServiceState sets each identity's derived state: active becomes sponsor_inactive when no sponsor's session
// is live (deactivated by SCIM, or their credentials cut off), the state CheckSession names. One live sponsor, the
// sponsor or a co-sponsor, keeps the identity active.
func (s *Server) withServiceState(r *http.Request, sis ...*types.ServiceIdentity) error {
	for _, si := range sis {
		si.State = si.BaseState()
		if si.State != types.ServiceIdentityActive {
			continue
		}
		live, err := s.anySponsorLive(r.Context(), *si)
		if err != nil {
			return err
		}
		if !live {
			si.State = types.ServiceIdentitySponsorInactive
		}
	}
	return nil
}

// anySponsorLive reports whether the session of any of si's current sponsors is live, asked of each in turn until
// one is. Without a revocation store no session can be checked, so none is live.
func (s *Server) anySponsorLive(ctx context.Context, si types.ServiceIdentity) (bool, error) {
	for _, p := range si.Sponsors() {
		if live, err := s.sponsorSessionLive(ctx, p); err != nil || live {
			return live, err
		}
	}
	return false, nil
}

// sponsorSessionLive reports whether person's session is live now. Without a revocation store none is.
func (s *Server) sponsorSessionLive(ctx context.Context, person string) (bool, error) {
	if s.cfg.SessionRevocations == nil {
		return false, nil
	}
	status, err := oidc.CheckSession(ctx, s.cfg.SessionRevocations, person, "", oidc.Issue{At: s.cfg.Now()}, -1)
	return status == oidc.SessionLive, err
}

// serviceIdentityRequest IS the SDK's body (dto_alias_test.go pins it).
type serviceIdentityRequest = client.CreateServiceIdentityRequest

func (s *Server) handleCreateServiceIdentity(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	var req serviceIdentityRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	ctx := r.Context()
	if !serviceNameRE.MatchString(req.Name) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentityNameInvalid, "name: lowercase letters, digits and hyphens, starting with a letter, 3 to 63 characters")
		return
	}
	if !serviceDescriptionOK(w, req.Description) {
		return
	}
	if !s.serviceSponsorShape(req.Sponsor) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
		return
	}
	userType := cmp.Or(req.UserType, types.UserTypeStandard)
	switch known, err := s.userTypeExists(ctx, userType); {
	case err != nil:
		writeServerError(w, r, "look up user type", err)
		return
	case !known:
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentityUserTypeUnknown, "user_type: no such user type")
		return
	}
	si := types.ServiceIdentity{
		Name: req.Name, Description: req.Description, Sponsor: req.Sponsor, UserType: userType,
		CreatedBy: principalFromRequest(r), SponsorCap: req.SponsorCap, Controller: req.Controller,
	}
	if req.SponsorCap && !s.sponsorCapNeedsSSO(w) {
		return
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	if mode == govQueue {
		s.holdServiceIdentityCreate(w, r, si)
		return
	}
	created, err := ss.CreateServiceIdentity(ctx, si)
	if writeServiceCreateError(w, r, err) {
		return
	}
	// The identity is committed: its row is written even when the sponsor's session cannot be read.
	stateErr := s.withServiceState(r, &created)
	data := map[string]any{"sponsor": created.Sponsor, "user_type": created.UserType, "sponsor_cap": created.SponsorCap}
	if created.Controller {
		data["controller"] = true
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"service_identity.create", created.Principal(), "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindServiceIdentity, created.Principal(), "success", nil)
	}
	if stateErr != nil {
		writeServerError(w, r, "read the sponsor's session", stateErr)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// writeServiceCreateError answers a CreateServiceIdentity error (a held create's dry run included) and
// reports whether it wrote one.
func writeServiceCreateError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrServiceNameTaken):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityNameTaken, "that name is already used by a service identity or a principal")
	case errors.Is(err, store.ErrServiceSponsorInvalid):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
	case errors.Is(err, store.ErrServiceUserTypeUnknown):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentityUserTypeUnknown, "user_type: no such user type")
	default:
		writeServerError(w, r, "create service identity", err)
	}
	return true
}

const serviceSponsorMsg = "sponsor: exactly the principal of a signed-in person, as the identity provider names them; an email or an entra: alias is refused"

// serviceSponsorShape is the shape check on a sponsor before the store asks whether a bound person holds
// it; no reserved mechanism principal is ever bound to an identity row, so the store refuses those.
func (s *Server) serviceSponsorShape(sponsor string) bool {
	return validSubject(sponsor) && !isServicePrincipal(sponsor)
}

func serviceDescriptionOK(w http.ResponseWriter, d string) bool {
	if utf8.RuneCountInString(d) > serviceDescriptionMaxLen || !controlCharFree(d) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentityDescriptionInvalid, "description: at most 200 characters, no control characters")
		return false
	}
	return true
}

// handleListServiceIdentities lists every identity; ?sponsor=<principal> narrows the list to the ones that person
// sponsors, which is how the console's sign-out dialog finds the services to offer to suspend.
func (s *Server) handleListServiceIdentities(w http.ResponseWriter, r *http.Request) {
	s.listServiceIdentities(w, r, r.URL.Query().Get("sponsor"))
}

func (s *Server) handleListMyServiceIdentities(w http.ResponseWriter, r *http.Request) {
	sub := oidcHumanFromContext(r.Context())
	if _, ok := s.serviceStoreOr409(w); !ok {
		return
	}
	if sub == "" {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenNoHuman, apiTokenNoHumanRefusal)
		return
	}
	s.listServiceIdentities(w, r, sub)
}

func (s *Server) listServiceIdentities(w http.ResponseWriter, r *http.Request, sponsor string) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	servePage(w, r, page, func(p store.Page) ([]types.ServiceIdentity, error) {
		out, err := ss.ListServiceIdentities(r.Context(), sponsor, p)
		if err != nil {
			return nil, err
		}
		for i := range out {
			if err := s.withServiceState(r, &out[i]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}, nil)
}

func (s *Server) handleGetServiceIdentity(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	si, err := ss.GetServiceIdentity(r.Context(), chi.URLParam(r, "name"))
	if notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound) {
		return
	}
	if err == nil {
		err = s.withServiceState(r, &si)
	}
	if err != nil {
		writeServerError(w, r, "read service identity", err)
		return
	}
	writeJSON(w, http.StatusOK, si)
}

// sponsorCapNeedsSSO answers 409 needs_sso and reports false when the server has no single sign-on: the cap reads
// the sponsor's sign-in, so it cannot be turned on without it. It runs before the four-eyes hold, so a held
// write cannot carry it.
func (s *Server) sponsorCapNeedsSSO(w http.ResponseWriter) bool {
	if s.cfg.OIDC != nil {
		return true
	}
	writeErrorReason(w, http.StatusConflict, reasonNeedsSSO, "sponsor_cap needs single sign-on: the cap reads the sponsor's sign-in")
	return false
}

// serviceUpdateHeld reports whether a PATCH is a governance write: it changes the sponsor, turns the
// sponsor cap off or sets a prewrapped image prefix. Only these are held for a second person.
func serviceUpdateHeld(req updateServiceIdentityRequest) bool {
	return req.Sponsor != nil || (req.SponsorCap != nil && !*req.SponsorCap) || (req.PrewrappedPrefix != nil && *req.PrewrappedPrefix != "")
}

// updateServiceIdentityRequest IS the SDK's body (dto_alias_test.go pins it): the fields present change.
type updateServiceIdentityRequest = client.UpdateServiceIdentityRequest

// serviceUpdateGate applies the four-eyes hold to a PATCH. A PATCH that changes the sponsor or turns the sponsor
// cap off is a governance write, held whole. A sponsor that names the current one, or a cap-off on an uncapped
// identity, changes nothing there and is dropped first; the rest applies directly unless it still does one of
// the two. A PATCH that sets or changes the prewrapped prefix is held the same way. A removal applies directly,
// unless the same PATCH carries a held write: the PATCH is then held whole, the removal included, as a suspend sent
// with a sponsor change is. It returns the request left to apply and the write mode, and done when it has answered.
func (s *Server) serviceUpdateGate(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string, req updateServiceIdentityRequest) (updateServiceIdentityRequest, govWriteMode, bool) {
	mode := govDirect
	if !serviceUpdateHeld(req) || !envEnabled(envGovernanceSecondHuman) {
		return req, mode, false
	}
	cur, err := ss.GetServiceIdentity(r.Context(), name)
	if notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound) {
		return req, mode, true
	}
	if err != nil {
		writeServerError(w, r, "read service identity", err)
		return req, mode, true
	}
	if req.Sponsor != nil && cur.Sponsor == *req.Sponsor {
		req.Sponsor = nil
	}
	if req.SponsorCap != nil && !*req.SponsorCap && !cur.SponsorCap {
		req.SponsorCap = nil
	}
	// A prefix named beside a real sponsor move is kept even when it equals the old sponsorship's: it is then a grant
	// to the new sponsorship (the store binds it to the new sponsor_since), not a no-op.
	if req.PrewrappedPrefix != nil && req.Sponsor == nil && *req.PrewrappedPrefix == cur.PrewrappedPrefix {
		req.PrewrappedPrefix = nil
	}
	if !serviceUpdateHeld(req) {
		return req, mode, false
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return req, mode, true
	}
	if mode == govQueue {
		s.holdServiceIdentityUpdate(w, r, cur, req)
		return req, mode, true
	}
	return req, mode, false
}

func (s *Server) handleUpdateServiceIdentity(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	var req updateServiceIdentityRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if req.Description == nil && req.Sponsor == nil && req.Suspended == nil && req.SponsorCap == nil && req.PrewrappedPrefix == nil {
		writeErrorReason(w, http.StatusBadRequest, reasonServiceIdentityPatchEmpty, "name at least one of description, sponsor, suspended, sponsor_cap or prewrapped_prefix")
		return
	}
	if req.Description != nil && !serviceDescriptionOK(w, *req.Description) {
		return
	}
	if req.Sponsor != nil && !s.serviceSponsorShape(*req.Sponsor) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
		return
	}
	if req.PrewrappedPrefix != nil && *req.PrewrappedPrefix != "" && !servicePrewrappedPrefixOK(*req.PrewrappedPrefix) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentityPrewrappedPrefixInvalid, servicePrewrappedPrefixMsg)
		return
	}
	if req.SponsorCap != nil && *req.SponsorCap && !s.sponsorCapNeedsSSO(w) {
		return
	}
	if req.SponsorCap != nil && *req.SponsorCap {
		checked, ok := s.capTurnOnAdmitsCoSponsors(w, r, ss, chi.URLParam(r, "name"), req.Sponsor)
		if !ok {
			return
		}
		r = r.WithContext(withCoSponsorsChecked(r.Context(), checked))
	}
	req, mode, done := s.serviceUpdateGate(w, r, ss, chi.URLParam(r, "name"), req)
	if done {
		return
	}
	s.applyServiceIdentityUpdate(w, r, ss, req, mode, false)
}

// applyServiceIdentityUpdate commits req to the identity named in the path, writes the service_identity.update row,
// ends its runs when it is suspended or moved to a new sponsor and answers. control is an identity controller's call (handleControlServiceIdentity):
// it refuses an identity controller as the target and a resume of a suspension the caller did not make, marks the row
// with scope identity_control, and answers the receipt instead of the record.
func (s *Server) applyServiceIdentityUpdate(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, req updateServiceIdentityRequest, mode govWriteMode, control bool) {
	ctx, name := r.Context(), chi.URLParam(r, "name")
	ch := serviceIdentityChangeOf(req, principalFromRequest(r))
	if control {
		ch.TargetNotController = true
		if req.Suspended != nil && !*req.Suspended {
			ch.ResumeOnlyIfSuspendedBy = principalFromRequest(r)
		}
	}
	ch.CoSponsorsChecked = coSponsorsCheckedFrom(ctx)
	changed, err := ss.UpdateServiceIdentity(ctx, name, ch)
	if control && s.writeControlError(w, r, name, err) {
		return
	}
	if writeServiceUpdateError(w, r, err) {
		return
	}
	// The change is committed: its row is written even when the sponsor's session cannot be read, with the
	// state the identity's own row gives.
	stateErr := s.withServiceState(r, &changed.After)
	if stateErr != nil {
		changed.After.State = changed.After.BaseState()
	}
	data := serviceUpdateAuditData(changed)
	data["state"] = changed.After.State
	if control {
		data["scope"] = identityControlScope
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"service_identity.update", changed.After.Principal(), "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindServiceIdentity, changed.After.Principal(), "success", nil)
	}
	// A suspended identity's live runs end now; a PATCH that suspends it again ends any a failure left. A
	// hand-over to a new sponsor ends them the same way: no run started under the outgoing sponsor goes on
	// under the incoming one. The change is committed, and the same hand-over again moves nothing and ends
	// nothing, so the 500 names the remedy an approval's does (serviceRunsNotEnded). The answer is written
	// here, whatever class the wrapped error is: writeServerError would answer a refused lock 503 or a cap
	// error 422, and the sentence naming the remedy would be lost.
	if reason, ends := serviceRunsEndReason(req, changed); ends {
		if _, _, err := s.endServiceRunsWhere(r, changed.After.Principal(), reason, s.changedRunsPick(changed, reason)); err != nil {
			writeErrorReason(w, http.StatusInternalServerError, reasonInternalError, loggedMsg(r.Context(), serviceRunsNotEnded, err))
			return
		}
	}
	if stateErr != nil {
		writeServerError(w, r, "read the sponsor's session", stateErr)
		return
	}
	writeServiceIdentityAnswer(w, changed.After, control)
}

// serviceRunsEndReason is the run.kill reason a committed update ends the identity's live runs with, and whether
// it ends them: a suspend ends them as service_identity_suspended, also when it moves the sponsor too, and a move
// of the sponsor alone as service_sponsor_changed. A PATCH that names the current sponsor moves nothing.
func serviceRunsEndReason(req updateServiceIdentityRequest, changed store.ServiceIdentityChanged) (string, bool) {
	switch {
	case req.Suspended != nil && *req.Suspended:
		return killReasonServiceSuspended, true
	case changed.After.Sponsor != changed.Before.Sponsor:
		return killReasonServiceSponsorChanged, true
	}
	return "", false
}

// serviceUpdateAuditData is service_identity.update's data without the state: the tokens revoked, and
// what changed, and how many running prewrapped image checks it ended.
func serviceUpdateAuditData(changed store.ServiceIdentityChanged) map[string]any {
	data := map[string]any{"tokens_revoked": changed.TokensRevoked, "trusts_removed": changed.TrustsRemoved,
		"checks_ended": changed.ChecksEnded}
	if changed.After.PrewrappedPrefix != changed.Before.PrewrappedPrefix {
		data["prewrapped_prefix_from"], data["prewrapped_prefix_to"] = changed.Before.PrewrappedPrefix, changed.After.PrewrappedPrefix
	}
	if changed.After.Sponsor != changed.Before.Sponsor {
		data["sponsor_from"], data["sponsor_to"] = changed.Before.Sponsor, changed.After.Sponsor
	}
	if changed.After.Description != changed.Before.Description {
		data["description_changed"] = true
	}
	if changed.After.SponsorCap != changed.Before.SponsorCap {
		data["sponsor_cap"] = changed.After.SponsorCap
	}
	return data
}

// writeServiceUpdateError answers an UpdateServiceIdentity error (a held change's dry run included) and
// reports whether it wrote one.
func writeServiceUpdateError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound):
	case errors.Is(err, store.ErrServiceIdentityInactive):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "the service identity is retired")
	case errors.Is(err, store.ErrServiceSponsorInvalid):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
	case errors.Is(err, store.ErrServiceSponsorsChanged):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentitySponsorsChanged, serviceSponsorsChangedMsg)
	default:
		writeServerError(w, r, "update service identity", err)
	}
	return true
}

func (s *Server) handleRetireServiceIdentity(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	s.retireServiceIdentity(w, r, ss, chi.URLParam(r, "name"), false)
}

// retireServiceIdentity retires name and ends everything it held, then answers. control is an identity controller's
// call (handleControlServiceIdentity): the row carries scope identity_control and the answer is the receipt.
func (s *Server) retireServiceIdentity(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string, control bool) {
	ctx := r.Context()
	retired, err := ss.RetireServiceIdentity(ctx, name, principalFromRequest(r))
	actorType, actor := actorTypeFromRequest(r), principalFromRequest(r)
	switch {
	case control && s.writeControlError(w, r, name, err):
		return
	case notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound):
		return
	case errors.Is(err, store.ErrServiceIdentityInactive):
		// Already retired: the retire row was written by the call that retired it, and only the erase is
		// left to do. It is idempotent, so a retire whose erase failed is finished by calling DELETE again.
		var gerr error
		if retired.After, gerr = ss.GetServiceIdentity(ctx, name); gerr != nil {
			writeServerError(w, r, "read service identity", gerr)
			return
		}
	case err != nil:
		writeServerError(w, r, "retire service identity", err)
		return
	default:
		data := map[string]any{"tokens_revoked": retired.TokensRevoked, "trusts_removed": retired.TrustsRemoved,
			"checks_ended": retired.ChecksEnded}
		if control {
			data["scope"] = identityControlScope
		}
		s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "service_identity.retire", retired.After.Principal(), "success", mustJSON(data)))
	}
	// So do its runs waiting in a pool's queue: a retired identity's run never starts.
	if _, err := s.cancelQueuedRunsOf(ctx, retired.After.Principal(), queueCancelServiceRetired); err != nil {
		writeServerError(w, r, "cancel the service identity's waiting runs", err)
		return
	}
	// And its live runs end, before their credentials are erased; the same DELETE run again ends any left.
	if _, err := s.endServiceRuns(r, retired.After.Principal(), queueCancelServiceRetired); err != nil {
		writeServerError(w, r, "end the service identity's runs", err)
		return
	}
	// The identity's stored credentials go with it, beside the retire row. The retire is already durable,
	// so a failure here is recorded and answered 500, and the same DELETE run again erases them.
	if s.cfg.Secrets != nil {
		principal := retired.After.Principal()
		var rep secretstore.EraseReport
		// No Azure DevOps token is ever created in a service identity's name (adoLaneOwner declines one), so
		// there is no refused revoke to report.
		_, _, eerr := s.eraseCredentialsScope(ctx, principal, nil, &rep)
		outcome := "success"
		if eerr != nil {
			outcome = "failure"
		}
		s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "credential.erase", principal, outcome, withSecretOwner(credentialEraseData(rep), principal, true)))
		if eerr != nil {
			writeServerError(w, r, "erase the service identity's credentials", eerr)
			return
		}
	}
	if err := s.withServiceState(r, &retired.After); err != nil {
		writeServerError(w, r, "read the sponsor's session", err)
		return
	}
	writeServiceIdentityAnswer(w, retired.After, control)
}

// The run.kill reasons of a service identity's runs ended by its suspension, by a hand-over to a new sponsor
// (the reason a renewal of such a run is denied with, serviceRunRefusal) and by its sponsor's suspension (a SCIM
// suspension). A retire's is queueCancelServiceRetired, the reason its waiting runs are cancelled with.
const (
	killReasonServiceSuspended       = "service_identity_suspended"
	killReasonServiceSponsorChanged  = "service_sponsor_changed"
	killReasonServiceSponsorInactive = "service_sponsor_inactive"
)

// endServiceRuns ends every live run of the service identity principal through the kill a SCIM suspension
// ends a person's runs with (teardownRunAs): the same bound per run, and a run.kill row as the caller with
// reason. It runs detached from the request, so a caller who goes away does not leave half the runs. Every
// run is tried; left is the runs whose kill failed, and the error joins the failures.
func (s *Server) endServiceRuns(r *http.Request, principal, reason string) (left []uuid.UUID, err error) {
	_, left, err = s.endServiceRunsWhere(r, principal, reason, nil)
	return left, err
}

// endServiceRunsWhere is endServiceRuns for the runs pick keeps (every run when it is nil). A run pick cannot judge
// is left, as one whose kill failed is. ended counts the runs killed.
//
// Each run is marked teardown owed (store.TeardownOwed) before its kill and cleared once the kill confirms its
// teardown. The kill makes the run KILLED before it stops the sandbox and revokes the credentials, so a run whose
// teardown failed is no longer live; the mark keeps it on the list, and a repeated suspend or retire tears it down
// again and answers success only once that is done (a repeated hand-over moves nothing and ends nothing). A run
// whose mark cannot be written is left live and unkilled.
func (s *Server) endServiceRunsWhere(r *http.Request, principal, reason string, pick func(context.Context, types.AgentRun) (bool, error)) (ended int, left []uuid.UUID, err error) {
	ls, ok := s.cfg.Store.(store.LeaverStore)
	if !ok {
		return 0, nil, nil
	}
	ctx := context.WithoutCancel(r.Context())
	owed, _ := s.cfg.Store.(store.TeardownOwed)
	var runs []types.AgentRun
	if owed != nil {
		runs, err = owed.ListRunsToEndBy(ctx, principal)
	} else {
		runs, err = ls.ListNonTerminalRunsBy(ctx, principal)
	}
	if err != nil {
		return 0, nil, err
	}
	killerType, killer := actorTypeFromRequest(r), principalFromRequest(r)
	var errs []error
	for _, run := range runs {
		if pick != nil {
			keep, perr := pick(ctx, run)
			if perr != nil {
				left, errs = append(left, run.ID), append(errs, perr)
				continue
			}
			if !keep {
				continue
			}
		}
		if kerr := s.endServiceRun(ctx, owed, run.ID, killerType, killer, reason); kerr != nil {
			left, errs = append(left, run.ID), append(errs, kerr)
			continue
		}
		ended++
	}
	return ended, left, errors.Join(errs...)
}

// changedRunsPick is the endServiceRunsWhere pick of the runs a committed change ends with reason, nil (every run)
// for any other reason. Both changes end the runs their transaction captured (store.ServiceIdentityChanged.RunsToEnd).
//
// A suspension also ends any other listed run while the identity is still under that suspension, read once after the
// list: a run admitted as the suspension committed is ended too, but once the identity was resumed or suspended again,
// a run the suspension did not capture may have been admitted since and is not its own. A read that fails ends no
// such run and is its error, so the run is left and the failure reported; the captured runs still end.
//
// A hand-over also ends a listed run created before the capture (RunsCapturedAt, on the database's clock, as a run's
// created_at is), which was admitted under the outgoing sponsor. A run the incoming sponsor admitted after it goes on.
// Without that instant only the captured runs end.
func (s *Server) changedRunsPick(changed store.ServiceIdentityChanged, reason string) func(context.Context, types.AgentRun) (bool, error) {
	captured := make(map[uuid.UUID]bool, len(changed.RunsToEnd))
	for _, id := range changed.RunsToEnd {
		captured[id] = true
	}
	if reason == killReasonServiceSponsorChanged {
		return func(_ context.Context, run types.AgentRun) (bool, error) {
			return captured[run.ID] || (!changed.RunsCapturedAt.IsZero() && run.CreatedAt.Before(changed.RunsCapturedAt)), nil
		}
	}
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if reason != killReasonServiceSuspended || !ok || changed.After.SuspendedAt == nil {
		return nil
	}
	read, current := false, false
	var readErr error
	return func(ctx context.Context, run types.AgentRun) (bool, error) {
		if captured[run.ID] {
			return true, nil
		}
		if !read {
			read = true
			si, err := ss.GetServiceIdentity(ctx, changed.After.Name)
			if err != nil {
				readErr = fmt.Errorf("read service identity %s to tell its suspension's runs: %w", changed.After.Name, err)
			}
			current = err == nil && si.SuspendedAt != nil && si.SuspendedAt.Equal(*changed.After.SuspendedAt)
		}
		return current, readErr
	}
}

// endServiceRun is endServiceRunsWhere's kill of one run, between its teardown owed mark and the mark's clear. A
// mark that cannot be written holds the kill back and is returned as the run's failure: a run killed with no mark
// would leave a failed teardown nothing to find it by, while the run left live stays on the list and the same
// request again ends it. A clear that fails is logged: the run is torn down, and the next end of the identity's runs
// tears it down once more and clears it.
func (s *Server) endServiceRun(ctx context.Context, owed store.TeardownOwed, runID uuid.UUID, killerType types.ActorType, killer, reason string) error {
	if owed != nil {
		if err := owed.MarkTeardownOwed(ctx, runID); err != nil {
			return fmt.Errorf("run %s is not killed: %w", runID, err)
		}
	}
	if err := s.teardownRunAs(ctx, runID, killerType, killer, func(types.AgentRun) string { return reason }); err != nil {
		return err
	}
	if owed != nil {
		if err := owed.ClearTeardownOwed(ctx, runID); err != nil {
			slog.WarnContext(ctx, "api: clearing a run's teardown owed mark failed", slog.String("run_id", runID.String()), slog.Any("err", err))
		}
	}
	return nil
}

// serviceRunsNotEnded is an approval's detail, and the direct PATCH's 500, when the suspension or hand-over it
// applied could not end every live run. A repeat of a hand-over moves nothing, so the remedy is a suspend.
const serviceRunsNotEnded = "The change is applied, but Wardyn could not end every live run of the service identity. " +
	"End them with PATCH /service-identities/{name} and suspended true."

// serviceSponsorRemovalRunsNotEnded is an approved co-sponsor removal's detail, and the direct removal's 500, when it
// could not end every run of the removed person that it was to end and knows which. Suspending the identity would end
// every run of it, so the remedy is the runs.
const serviceSponsorRemovalRunsNotEnded = "The removal is applied, but Wardyn could not end every run of the removed person that it was to end; " +
	"the service_identity.sponsor.remove audit row's runs_left names them. Stop each with POST /runs/{id}/kill."

// serviceSponsorRemovalRunsUnread is serviceSponsorRemovalRunsNotEnded's answer when the identity's run list itself
// could not be read, so no run is named.
const serviceSponsorRemovalRunsUnread = "The removal is applied, but Wardyn could not read which runs of the removed person it was to end. " +
	"List the identity's runs with GET /api/v1/runs and stop each with POST /runs/{id}/kill."

// approvedSuspendRunsData ends the live runs of a service identity whose suspension or hand-over an approval applied
// (change) that pick keeps (changedRunsPick), each run.kill row naming reason (serviceRunsEndReason). The approval has committed, so a failure
// cannot refuse it: the data, added to the approval's service_identity.update row, says runs_end_failed and names
// the runs still live (none when they could not be read), and the approval's answer says so. A PATCH with
// suspended true, or a DELETE, ends them.
func (s *Server) approvedSuspendRunsData(r *http.Request, principal string, change uuid.UUID, reason string, pick func(context.Context, types.AgentRun) (bool, error)) map[string]any {
	_, left, err := s.endServiceRunsWhere(r, principal, reason, pick)
	if err == nil {
		return nil
	}
	what := "an approved suspension"
	if reason == killReasonServiceSponsorChanged {
		what = "an approved sponsor hand-over"
	}
	slog.WarnContext(r.Context(), "api: "+what+" left service identity runs live; PATCH suspended true to end them",
		slog.String("service", principal), slog.String("change_id", change.String()), slog.Any("err", err))
	ids := make([]string, 0, len(left))
	for _, id := range left {
		ids = append(ids, id.String())
	}
	return map[string]any{"runs_end_failed": true, "runs_left": ids}
}

// sponsoredIdentity is the sponsor-only read behind the token routes: an identity the caller sponsors now, as its
// sponsor or a co-sponsor, or false after the 403 (no signed-in human), or the 404 every non-sponsor gets, byte for
// byte the missing name's.
func (s *Server) sponsoredIdentity(w http.ResponseWriter, r *http.Request, sub string) (store.ServiceIdentityStore, types.ServiceIdentity, bool) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return nil, types.ServiceIdentity{}, false
	}
	si, err := ss.GetServiceIdentity(r.Context(), chi.URLParam(r, "name"))
	if _, sponsors := si.SponsorshipOf(sub); errors.Is(err, store.ErrNotFound) || (err == nil && !sponsors) {
		writeErrorReason(w, http.StatusNotFound, reasonServiceIdentityNotFound, serviceNotFoundMsg)
		return nil, si, false
	}
	if err != nil {
		writeServerError(w, r, "read service identity", err)
		return nil, si, false
	}
	return ss, si, true
}

// serviceTokenRequest IS the SDK's body (dto_alias_test.go pins it).
type serviceTokenRequest = client.MintServiceTokenRequest

// handleMintServiceToken is POST /api/v1/me/service-identities/{name}/tokens: the sponsor, signed in,
// mints a token of the service identity and gets the plaintext once (D4). It shares the self-mint's
// guards, so a token, the admin token, a portal and member mode are refused as for POST /me/tokens, and
// the late session re-check closes the same window; the row is the service's, not the sponsor's.
func (s *Server) handleMintServiceToken(w http.ResponseWriter, r *http.Request) {
	authorizedAt := s.cfg.Now().UTC() // before the body is read, for the reason handleCreateAPIToken gives
	var req serviceTokenRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	sub, ok := s.mintGuards(w, r, "me.service_identities.tokens")
	if !ok {
		return
	}
	ss, si, ok := s.sponsoredIdentity(w, r, sub)
	if !ok {
		return
	}
	// A co-sponsor's token is judged by the sponsor's session on an older replica, so it is not minted while one is connected.
	if sub != si.Sponsor && s.refuseServiceSponsorsPeers(w, r) {
		return
	}
	if si.Controller && !s.isSecurityOperator(r.Context()) {
		writeErrorReason(w, http.StatusForbidden, reasonIdentityControlMintTier, "only a security operator can mint the token of an identity controller")
		return
	}
	if !si.Usable() {
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "this service identity is "+string(si.BaseState())+"; its tokens cannot be minted")
		return
	}
	name, ok := apiTokenName(w, req.Name)
	if !ok {
		return
	}
	kind, ok := apiTokenMintKind(w, req.Kind)
	if !ok {
		return
	}
	if si.Controller && kind == types.APITokenKindInbound {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonIdentityControlInbound, "an identity controller holds no inbound token")
		return
	}
	lifetime, clampedFrom, ok := s.serviceTokenLifetime(w, req.TTLSeconds)
	if !ok {
		return
	}
	// A sponsor's session can only be checked against a revocation store; without one the token could
	// never authenticate (verifyServiceToken refuses it), so the mint is refused rather than handed out dead.
	if s.cfg.SessionRevocations == nil {
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "this deployment cannot check the sponsor's session, so a service token would never authenticate")
		return
	}
	// A token is judged by its own sponsor's session, the caller's, so a caller whose session is not live is
	// refused the way a suspended or retired identity's mint is: the token would be refused at once. Another
	// sponsor's live session does not stand in for it.
	live, err := s.sponsorSessionLive(r.Context(), sub)
	if err != nil {
		writeServerError(w, r, "read the sponsor's session", err)
		return
	}
	if !live {
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "this service identity's sponsor is not active; its tokens cannot be minted")
		return
	}
	// The token records the revocation sequence read now, at its mint, and not the one the sponsor's
	// session carries, so the number sits the same way against every principal's cuts: a cut of the
	// sponsor, of the service principal or of everyone made before this read is at or below it, and one
	// made after is above it. The read comes BEFORE the sponsor's late re-check: a cut of the sponsor the
	// read covers has committed, so the re-check sees it and refuses the mint, and one it does not cover
	// draws a greater sequence and ends the token.
	issue, ierr := s.mintIssue(r.Context(), si.Principal(), authorizedAt)
	if ierr != nil {
		writeServerError(w, r, "create api token", ierr)
		return
	}
	if _, ok := s.mintSessionLive(w, r, sub, authorizedAt); !ok {
		return
	}
	expires := authorizedAt.Add(lifetime)
	// RevSeq orders the token against its sponsor's revocation cuts (verifyServiceToken) and its own
	// principal's (a queued launch's owner check).
	row := types.APIToken{
		ID: uuid.New(), Principal: si.Principal(), Role: oidc.RoleUser, UserType: si.UserType, Groups: []string{},
		GroupsTruncated: new(bool), Name: name, CreatedAt: authorizedAt, ExpiresAt: &expires, RevSeq: issue.Seq, Kind: kind,
	}
	prefix := apiTokenPrefix
	if si.Controller {
		prefix = controllerTokenPrefix
	}
	plaintext := newBearer(prefix)
	created, err := ss.CreateServiceToken(guardOwner(r.Context(), sub), si.Name, sub, apiTokenMaxPerPrincipal, row, plaintext)
	switch {
	case errors.Is(err, store.ErrServiceTokenCap):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAPITokenCapReached,
			fmt.Sprintf("too many live API tokens (max %d) — revoke one first", apiTokenMaxPerPrincipal))
		return
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonServiceIdentityNotFound, serviceNotFoundMsg)
		return
	case errors.Is(err, store.ErrServiceIdentityInactive):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "this service identity is no longer active under you; its tokens cannot be minted")
		return
	case err != nil:
		writeServerError(w, r, "create service token", err)
		return
	}
	created.Token = plaintext
	detail := mintAuditDetail(created, clampedFrom, nil)
	detail["service_identity"] = si.Name
	if si.Controller {
		detail["controller"] = true
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"service_identity.token.create", created.ID.String(), "success", mustJSON(detail)))
	writeJSON(w, http.StatusCreated, created)
}

// serviceTokenLifetime resolves the lifetime of a token minted at a service identity's door, of either kind:
// always an expiry, defaulting to and at most serviceTokenLimit. The second result is the lifetime asked for
// when it was cut down, 0 when it was not.
func (s *Server) serviceTokenLifetime(w http.ResponseWriter, requested int64) (life, clampedFrom time.Duration, ok bool) {
	return expiringTokenLifetime(w, requested, s.serviceTokenLimit())
}

// inboundTokenLifetime resolves a person's inbound token's lifetime: always an expiry, defaulting to and at
// most 90 days, or the deployment's cap when that is lower. WARDYN_SERVICE_TOKEN_MAX_TTL never reaches it.
func (s *Server) inboundTokenLifetime(w http.ResponseWriter, requested int64) (life, clampedFrom time.Duration, ok bool) {
	return expiringTokenLifetime(w, requested, s.personalExpiringLimit())
}

// serviceTokenLimit is the longest a service identity's token may live: WARDYN_SERVICE_TOKEN_MAX_TTL when it
// is set, held to 90 days (boot refuses more), and otherwise what personalExpiringLimit allows.
func (s *Server) serviceTokenLimit() time.Duration {
	if c := s.cfg.ServiceTokenMaxTTL; c > 0 {
		return min(c, serviceTokenMaxTTL)
	}
	return s.personalExpiringLimit()
}

// personalExpiringLimit is 90 days, or the deployment's cap when that is lower.
func (s *Server) personalExpiringLimit() time.Duration {
	if c := s.cfg.APITokenMaxTTL; c > 0 && c < serviceTokenMaxTTL {
		return c
	}
	return serviceTokenMaxTTL
}

// expiringTokenLifetime is the requested lifetime against limit: none asked for gets limit, more than limit
// is cut to it and the ask returned as clampedFrom. A request outside 0..a hundred years is a 400.
func expiringTokenLifetime(w http.ResponseWriter, requested int64, limit time.Duration) (life, clampedFrom time.Duration, ok bool) {
	if requested < 0 || requested > apiTokenMaxTTLSeconds {
		writeErrorReason(w, http.StatusBadRequest, reasonAPITokenTTLInvalid, "ttl_seconds: must be between 0 and a hundred years")
		return 0, 0, false
	}
	life = time.Duration(requested) * time.Second
	switch {
	case life == 0:
		return limit, 0, true
	case life > limit:
		return limit, life, true
	}
	return life, 0, true
}

// handleListServiceTokens is GET /api/v1/me/service-identities/{name}/tokens: the identity's tokens, to its
// sponsor only. No row carries the plaintext or the hash.
func (s *Server) handleListServiceTokens(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.sponsorHuman(w, r)
	if !ok {
		return
	}
	if _, si, ok := s.sponsoredIdentity(w, r, sub); ok {
		s.listAPITokensFor(w, r, si.Principal())
	}
}

// handleRevokeServiceToken is DELETE /api/v1/me/service-identities/{name}/tokens/{id}: the sponsor revokes
// one token of the identity. Another identity's token id answers the missing id's 404.
func (s *Server) handleRevokeServiceToken(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.sponsorHuman(w, r)
	if !ok {
		return
	}
	_, si, ok := s.sponsoredIdentity(w, r, sub)
	if !ok {
		return
	}
	id, ok := parseIDParam(w, r, "id", "api token")
	if !ok {
		return
	}
	revoked, err := s.cfg.Store.RevokeAPIToken(r.Context(), id, si.Principal(), s.cfg.Now().UTC())
	if notFoundIf(w, err, "api token", reasonAPITokenNotFoundEntity) {
		return
	}
	if err != nil {
		writeServerError(w, r, "revoke api token", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"token.revoke", revoked.ID.String(), "success",
		mustJSON(map[string]any{"principal": revoked.Principal, "name": revoked.Name, "minted_by": revoked.MintedBy, "service_identity": si.Name})))
	w.WriteHeader(http.StatusNoContent)
}

// sponsorHuman is the signed-in person behind a sponsor-only read or revoke, or false after the 403 the
// self-service routes give a caller with no person (the admin token, local mode answers needs_sso).
func (s *Server) sponsorHuman(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.cfg.LocalMode {
		writeErrorReason(w, http.StatusConflict, reasonNeedsSSO, "service identities need single sign-on: local mode has no person to sponsor one")
		return "", false
	}
	sub := oidcHumanFromContext(r.Context())
	if sub == "" {
		writeErrorReason(w, http.StatusForbidden, reasonAPITokenNoHuman, apiTokenNoHumanRefusal)
		return "", false
	}
	return sub, true
}
