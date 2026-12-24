// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mountDelegationRoutes mounts the portal surface (#1142): the anonymous-at-
// the-router token exchange, which authenticates the portal itself, and the
// portal registry. Registering a portal is the SUPER admin's alone (owner
// decision Q5); listing and revoking follow the device inventory onto the
// security tier, since a revoke only ever subtracts reach.
func (s *Server) mountDelegationRoutes(r chi.Router) {
	r.Post("/token", s.handleTokenExchange)
	r.Group(func(r chi.Router) {
		r.Use(s.humanOrAdminAuth)
		r.With(s.requireOperator).Post("/admin/delegates", s.handleRegisterDelegate)
		securityOps := r.With(s.requireSecurityOperator)
		securityOps.Get("/admin/delegates", s.handleListDelegates)
		securityOps.Delete("/admin/delegates/{id}", s.handleRevokeDelegate)
	})
}

// refuseDelegated answers a delegated request the allow-list's own 403
// delegation_scope, with its authz.denied row, and reports whether it did. A
// handler that must never act for a portal calls it itself, so an edit to
// delegationAllowed cannot open it (#1234).
func (s *Server) refuseDelegated(w http.ResponseWriter, r *http.Request) bool {
	if _, delegated := audit.DelegationFrom(r.Context()); !delegated {
		return false
	}
	return s.refuse(w, r, authz.Deny(authz.ReasonDelegationScope, r.URL.Path, delegationRefusal))
}

func (s *Server) delegateStoreOr501(w http.ResponseWriter) (store.DelegateStore, bool) {
	ds, ok := s.cfg.Store.(store.DelegateStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonDelegationStoreUnavailable, "delegation requires the Postgres store backend")
	}
	return ds, ok
}

type registerDelegateRequest struct {
	Name        string `json:"name"`
	IdPClientID string `json:"idp_client_id"`
	Group       string `json:"group"`
	// RunInUnder pins the portal to a governance unit, by id or exact name (run_portal_unit.go). Empty
	// is unpinned. It is set here only: changing it means registering a new portal.
	RunInUnder string `json:"run_in_under"`

	// The fields below belong to a portal with its own issuer (delegate_governance.go). On a registration
	// with no issuer, naming any of them is refused rather than ignored.
	Issuer         string `json:"issuer"`
	InternalIssuer string `json:"internal_issuer"`
	// TokenProfile is okta_access_token or okta_id_token; Audience and RequiredScopes belong to the first.
	TokenProfile   string   `json:"token_profile"`
	GroupsClaim    string   `json:"groups_claim"`
	EmailDomains   []string `json:"email_domains"`
	UserType       string   `json:"user_type"`
	Audience       string   `json:"audience"`
	RequiredScopes []string `json:"required_scopes"`
	// MaxSubjectTokenAgeSeconds (300-600, default 300) and GrantTTLSeconds (300 up to the first, default
	// the first) are pointers so that a stated 0 is refused and only an absent field takes the default.
	MaxSubjectTokenAgeSeconds *int                       `json:"max_subject_token_age_seconds"`
	GrantTTLSeconds           *int                       `json:"grant_ttl_seconds"`
	UISessionRenewal          bool                       `json:"ui_session_renewal"`
	PortalManagedAdmission    bool                       `json:"portal_managed_admission"`
	RequiredClaim             *types.PortalRequiredClaim `json:"required_claim"`
}

// delegateAudienceTrustedMsg refuses a portal over an inbound trust's audience (store.ErrDelegateAudienceTrusted):
// the exchange would stop honouring that trust.
const delegateAudienceTrustedMsg = "An inbound trust's audience is this portal's client id or audience. Remove the trust first, or use the portal's own client."

// handleRegisterDelegate is POST /api/v1/admin/delegates: register one portal
// and return its credential exactly once — the row keeps only its hash.
//
// The group is canonicalized the way a sign-in's group snapshot is
// (types.CanonicalGroupSubject), so it matches the exact string a person's
// token produces. The portal's IdP client id may not be this deployment's own,
// in any case or as its App ID URI: a subject token issued to Wardyn would then
// pass the audience check for it. run_in_under, when given, must name an existing unit.
func (s *Server) handleRegisterDelegate(w http.ResponseWriter, r *http.Request) {
	ds, ok := s.delegateStoreOr501(w)
	if !ok {
		return
	}
	var req registerDelegateRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > apiTokenNameMaxLen || !controlCharFree(name) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDelegateNameInvalid, "name: required, at most 200 bytes, no control characters")
		return
	}
	if req.Issuer != "" {
		s.registerIssuerDelegate(w, r, req, name)
		return
	}
	if ref := consolePathRefusal(req); ref != nil {
		ref.write(w)
		return
	}
	clientID := strings.TrimSpace(req.IdPClientID)
	if clientID == "" || len(clientID) > apiTokenNameMaxLen || !controlCharFree(clientID) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDelegateClientIDInvalid, "idp_client_id: required, at most 200 bytes, no control characters")
		return
	}
	if s.cfg.OIDC != nil && isOwnClientID(clientID, s.cfg.OIDC.ClientID()) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDelegateClientIDIsPortal, "idp_client_id: must be the portal's own client, not this deployment's")
		return
	}
	group, ok := types.CanonicalGroupSubject(req.Group)
	if !ok {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDelegateGroupInvalid, "group: required, printable ASCII")
		return
	}
	pin, ok := s.resolvePortalUnit(w, r, req.RunInUnder)
	if !ok {
		return
	}
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	row := types.Delegate{ID: uuid.New(), Name: name, IdPClientID: clientID, Group: group, RegisteredBy: principalFromRequest(r), RunInUnder: pin}
	raw := newBearer(delegateCredentialPrefix)
	if mode == govQueue {
		s.holdConsolePortal(w, r, row, raw)
		return
	}
	d, err := ds.CreateDelegate(r.Context(), row, raw)
	if errors.Is(err, store.ErrDelegateAudienceTrusted) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDelegateClientIDInvalid, delegateAudienceTrustedMsg)
		return
	}
	if err != nil {
		writeServerError(w, r, "register delegate", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"delegate.create", d.ID.String(), "success", mustJSON(consolePortalAudit(d))))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindConsolePortal, d.ID.String(), "success", nil)
	}
	d.Credential = raw
	writeJSON(w, http.StatusCreated, servedDelegate(d))
}

// servedDelegate is a portal as the API serves it. A console portal keeps the shape 0.10.0 served: the
// database gives every row an admission revision, but only an issuer portal has an admission rule it counts.
func servedDelegate(d types.Delegate) types.Delegate {
	if d.Issuer == "" {
		d.AdmissionRev = 0
	}
	return d
}

// isOwnClientID reports whether id names the deployment's own client, in any
// case or as its App ID URI (api://<client id>), the audience an Entra v1
// access token for an exposed API carries.
func isOwnClientID(id, own string) bool {
	return strings.EqualFold(strings.TrimPrefix(strings.ToLower(id), "api://"), own)
}

// handleListDelegates is GET /api/v1/admin/delegates: every registered portal,
// revoked ones included, newest first. Never a credential or its hash.
func (s *Server) handleListDelegates(w http.ResponseWriter, r *http.Request) {
	ds, ok := s.delegateStoreOr501(w)
	if !ok {
		return
	}
	list, err := ds.ListDelegates(r.Context())
	if err != nil {
		writeServerError(w, r, "list delegates", err)
		return
	}
	if list == nil {
		list = []types.Delegate{}
	}
	for i := range list {
		list[i] = servedDelegate(list[i])
	}
	writeJSON(w, http.StatusOK, list)
}

// handleRevokeDelegate is DELETE /api/v1/admin/delegates/{id}: the portal can
// no longer exchange, and every delegated token it holds answers 401 on its
// next request. Runs it launched keep running — they are the person's runs.
// With ?cut_in_flight=true (off by default) those runs also get no more
// gateway tokens (gatewayMintVia); on a portal already revoked it stamps the
// cut alone. Already revoked, or already cut, is 404 and writes no second row.
func (s *Server) handleRevokeDelegate(w http.ResponseWriter, r *http.Request) {
	ds, ok := s.delegateStoreOr501(w)
	if !ok {
		return
	}
	id, ok := parseIDParam(w, r, "id", "delegate")
	if !ok {
		return
	}
	cut, ok := cutInFlightOf(w, r)
	if !ok {
		return
	}
	d, inFlight, err := ds.RevokeDelegate(r.Context(), id, s.cfg.Now().UTC(), cut)
	if notFoundIf(w, err, "delegate", reasonDelegateNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "revoke delegate", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"delegate.revoke", d.ID.String(), "success", mustJSON(revokeAuditData(d, cut, inFlight))))
	w.WriteHeader(http.StatusNoContent)
}
