// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The operator's doors for a provider's service grant: the client secret's route, the grant's own removal,
// the clean-up retry, and the read model GET /model-providers adds. Every route is operator only, like every
// provider write, and takes the site-config document lock across its checks and its store call.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mountServiceGrantRoutes registers the service grant's routes on the operator-only group, beside the provider routes.
func (s *Server) mountServiceGrantRoutes(operatorOnly chi.Router) {
	operatorOnly.Put("/model-providers/{id}/service-grant/secret", s.handlePutServiceGrantSecret)
	operatorOnly.Post("/model-providers/{id}/service-grant/key", s.handlePostServiceGrantKey)
	operatorOnly.Delete("/model-providers/{id}/service-grant/secret", s.handleDeleteServiceGrantSecret)
	operatorOnly.Post("/model-providers/{id}/service-grant/secret/promote", s.handlePromoteServiceGrantSecret)
	operatorOnly.Delete("/model-providers/{id}/service-grant/secret/staged", s.handleDiscardServiceGrantSecret)
	operatorOnly.Delete("/model-providers/{id}/service-grant", s.handleDeleteServiceGrant)
	operatorOnly.Post("/service-grant-cleanups/{uid}/retry", s.handleRetryServiceGrantCleanup)
}

// putServiceGrantSecretRequest is the secret route's body: the value, and the destination the writer saw.
//
// Stage writes the value as the staged second secret and leaves the current one in use. ClientSecretValidUntil
// is the value's advisory end date; a write that leaves it out clears the date the replaced value had.
type putServiceGrantSecretRequest struct {
	Value                  string     `json:"value"`
	TokenURL               string     `json:"token_url"`
	ClientID               string     `json:"client_id"`
	BaseURL                string     `json:"base_url"`
	Stage                  bool       `json:"stage,omitempty"`
	ClientSecretValidUntil *time.Time `json:"client_secret_valid_until,omitempty"`
}

// The secret record's operations, as the audit row's operation names them.
const (
	serviceGrantSecretOpWrite   = "write"
	serviceGrantSecretOpStage   = "stage"
	serviceGrantSecretOpPromote = "promote"
	serviceGrantSecretOpDiscard = "discard"
)

const (
	mpServiceGrantSecretUnreadable  = "Wardyn could not read or delete this provider's service grant secret just now; retry"
	mpServiceGrantSecretUnsupported = "The secret store keeps no revision, so Wardyn deletes nothing; the record is kept"
	mpServiceGrantSecretChanged     = "The secret record was written by someone else while this request ran; it is kept. Read the provider again and retry"
	mpServiceGrantDestination       = "The provider's token URL, client id or gateway address is not the one this secret was written for; check them and write the secret again"
	mpServiceGrantSecretMissing     = "This provider has no client secret stored for its present token URL, client id and gateway address, so there is nothing to stage beside; write the secret without stage first"
	mpServiceGrantNothingStaged     = "This provider's service grant has no staged secret; stage one first"
	mpServiceGrantStagedKeyKept     = "This provider's service grant authenticates with a client secret, so its staged key cannot be promoted or discarded; set client_auth to private_key_jwt on the provider first, or write or delete the client secret, which also clears the staged key"
)

// serviceGrantRouteRow reads the live row for a route that holds the document lock: 404 for no such provider,
// 409 service_grant_not_configured for one with no grant. ok=false: the answer is written.
//
// forWrite is the secret route's PUT: a row that kept its uid after its grant was removed, whose secret record
// is still to be deleted, answers 409 service_grant_cleanup_pending, not "not configured".
func (s *Server) serviceGrantRouteRow(w http.ResponseWriter, r *http.Request, id string, forWrite bool) (types.ModelProvider, store.ServiceGrantDoc, bool) {
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return types.ModelProvider{}, store.ServiceGrantDoc{}, false
	}
	p, found := modelProviderByID(sc.ModelProviders, id)
	if !found {
		writeErrorReason(w, http.StatusNotFound, reasonModelProviderNotFoundEntity, "no such model provider")
		return p, store.ServiceGrantDoc{}, false
	}
	var doc store.ServiceGrantDoc
	if gs, ok := s.serviceGrantStore(); ok {
		if doc, err = gs.ServiceGrantDoc(r.Context()); err != nil {
			writeServerError(w, r, "read service grants", err)
			return p, doc, false
		}
	}
	if p.OIDC == nil || p.OIDC.ServiceGrant == nil {
		if _, pending := doc.Cleanups[p.UID]; pending && forWrite {
			writeErrorReason(w, http.StatusConflict, reasonServiceGrantCleanupPending, serviceGrantCleanupPendingMsg(p.ID))
		} else {
			writeErrorReason(w, http.StatusConflict, reasonServiceGrantNotConfigured, "provider has no service grant: "+id)
		}
		return p, doc, false
	}
	return p, doc, true
}

// handlePutServiceGrantSecret stores the client secret as one record with its destination.
//
//	PUT /api/v1/model-providers/{id}/service-grant/secret
func (s *Server) handlePutServiceGrantSecret(w http.ResponseWriter, r *http.Request) {
	var body putServiceGrantSecretRequest
	if !decodeStrict(w, r, &body) {
		return
	}
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	p, doc, ok := s.serviceGrantRouteRow(w, r, chi.URLParam(r, "id"), true)
	if !ok {
		return
	}
	ctx := r.Context()
	g := p.OIDC.ServiceGrant
	_, pending := doc.Cleanups[p.UID]
	op := serviceGrantSecretOpWrite
	if body.Stage {
		op = serviceGrantSecretOpStage
	}
	switch {
	case body.TokenURL != g.TokenURL || body.ClientID != g.ClientID || body.BaseURL != p.BaseURL:
		s.auditServiceGrantSecret(ctx, r, "model_provider.service_grant.secret_write", p, "failure",
			map[string]any{"operation": op, "reason": reasonServiceGrantDestinationChanged, "body_token_host": gatewayHost(body.TokenURL),
				"token_host": gatewayHost(g.TokenURL), "body_base_host": gatewayHost(body.BaseURL), "base_host": gatewayHost(p.BaseURL)})
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantDestinationChanged, mpServiceGrantDestination)
		return
	case pending:
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantCleanupPending, serviceGrantCleanupPendingMsg(p.ID))
		return
	case g.ClientAuth == types.ServiceGrantClientAuthPrivateKeyJWT:
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantClientAuthMismatch, mpServiceGrantWantsKey)
		return
	case !maskableServiceSecret(body.Value):
		writeErrorReason(w, http.StatusBadRequest, reasonSecretValueTooShort,
			"secret too short: must be at least 8 bytes, not counting a trailing line break, to be masked and scanned")
		return
	}
	if body.Stage {
		s.stageServiceGrantSecret(w, r, p, doc.SecretMeta[p.UID], body)
		return
	}
	rec := serviceGrantRecord{V: 1, TokenURL: g.TokenURL, ClientID: g.ClientID, BaseURL: p.BaseURL, ClientSecret: body.Value}
	if err := s.putServiceGrantRecord(ctx, serviceGrantSecretName(p.UID), rec); err != nil {
		writeServerError(w, r, "store the service grant secret", err)
		return
	}
	s.dropServiceGrantCache(p.UID)
	// The record is written whole, so a staged secret it held is gone, and so are the replaced value's dates.
	s.finishServiceGrantSecretWrite(w, r, p, store.ServiceGrantSecretMeta{ValidUntil: utcTimePtr(body.ClientSecretValidUntil)},
		op, body.ClientSecretValidUntil, doc.SecretMeta[p.UID].StagedAt != nil, nil, nil)
}

// finishServiceGrantSecretWrite is the end of a route that changed the record: it stores the dates, then audits the
// change as op, with the end date the request gave (validUntil, or nil) and whether the write dropped a staged
// secret. The record is already changed, so the success row is written whether or not the dates landed; a dates
// failure marks the row "dates":"failed" and still answers 500. The row never carries a value.
//
// more is merged into the row's data (a key operation's fields). created, when set, is the key that was made: the
// answer is 201 with it, and 204 otherwise.
func (s *Server) finishServiceGrantSecretWrite(w http.ResponseWriter, r *http.Request, p types.ModelProvider, meta store.ServiceGrantSecretMeta,
	op string, validUntil *time.Time, stagedDropped bool, more map[string]any, created *types.ServiceGrantKey) {
	datesErr := s.putServiceGrantSecretMeta(r.Context(), p.UID, meta)
	extra := map[string]any{"operation": op}
	for k, v := range more {
		extra[k] = v
	}
	if validUntil != nil {
		extra["client_secret_valid_until"] = validUntil.UTC().Format(time.RFC3339)
	}
	if stagedDropped {
		extra["staged_dropped"] = true
	}
	if datesErr != nil {
		extra["dates"] = "failed"
	}
	s.auditServiceGrantSecret(r.Context(), r, "model_provider.service_grant.secret_write", p, "success", extra)
	if datesErr != nil {
		writeServerError(w, r, "record the service grant secret's dates", datesErr)
		return
	}
	if created != nil {
		writeJSON(w, http.StatusCreated, created)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// stageServiceGrantSecret writes body's value as the record's staged secret beside the current one, which stays
// the one sent. The current record must be the one written for the grant's present destination.
func (s *Server) stageServiceGrantSecret(w http.ResponseWriter, r *http.Request, p types.ModelProvider, meta store.ServiceGrantSecretMeta, body putServiceGrantSecretRequest) {
	ctx := r.Context()
	err := s.editServiceGrantRecord(ctx, serviceGrantSecretName(p.UID), func(rec serviceGrantRecord) (serviceGrantRecord, error) {
		if rec.isKey() || !rec.destinationMatches(p) {
			return rec, errServiceGrantNoRecord
		}
		rec.StagedClientSecret = body.Value
		return rec, nil
	})
	switch {
	case errors.Is(err, errServiceGrantNoRecord):
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantSecretMissing, mpServiceGrantSecretMissing)
		return
	case err != nil:
		writeServerError(w, r, "stage the service grant secret", err)
		return
	}
	now := s.cfg.Now().UTC()
	meta.StagedAt, meta.StagedValidUntil = &now, utcTimePtr(body.ClientSecretValidUntil)
	s.finishServiceGrantSecretWrite(w, r, p, meta, serviceGrantSecretOpStage, body.ClientSecretValidUntil, false, nil, nil)
}

// handlePromoteServiceGrantSecret makes the staged secret the current one and drops the old current one. The
// staged secret's end date becomes the current secret's.
//
//	POST /api/v1/model-providers/{id}/service-grant/secret/promote
func (s *Server) handlePromoteServiceGrantSecret(w http.ResponseWriter, r *http.Request) {
	s.settleStagedServiceGrantSecret(w, r, serviceGrantSecretOpPromote)
}

// handleDiscardServiceGrantSecret drops the staged secret and keeps the current one.
//
//	DELETE /api/v1/model-providers/{id}/service-grant/secret/staged
func (s *Server) handleDiscardServiceGrantSecret(w http.ResponseWriter, r *http.Request) {
	s.settleStagedServiceGrantSecret(w, r, serviceGrantSecretOpDiscard)
}

// settleStagedServiceGrantSecret is a promotion or a discard of the staged secret: op is one of the two. A record
// that holds no staged secret answers 409 service_grant_nothing_staged and clears any staged dates kept for it.
func (s *Server) settleStagedServiceGrantSecret(w http.ResponseWriter, r *http.Request, op string) {
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	p, doc, ok := s.serviceGrantRouteRow(w, r, chi.URLParam(r, "id"), false)
	if !ok {
		return
	}
	ctx := r.Context()
	meta := doc.SecretMeta[p.UID]
	promote := op == serviceGrantSecretOpPromote
	next := store.ServiceGrantSecretMeta{ValidUntil: meta.ValidUntil, Key: meta.Key}
	// A promotion moves the staged end date over only while the staged dates are still kept: when an earlier
	// promotion moved them and then failed to write the record, a retry must not overwrite them.
	if promote && meta.StagedAt != nil {
		next.ValidUntil = meta.StagedValidUntil
	}
	// A promotion writes the dates before the record, inside the record's edit, so a retry after a failed record
	// write finds them already moved. If the record write then fails nothing is restored: the answer is 500, the
	// failure row says the dates moved, and the staged secret stays staged for the retry.
	//
	// A key record's dates and public half are rebuilt from the record itself, so a meta lost earlier is restored.
	// keyID is the key that was promoted, or discarded; it is empty for a client secret.
	var datesErr error
	datesMoved := false
	keyID := ""
	err := s.editServiceGrantRecord(ctx, serviceGrantSecretName(p.UID), func(rec serviceGrantRecord) (serviceGrantRecord, error) {
		if rec.stagedCredential() == "" {
			return rec, errServiceGrantNothingStaged
		}
		if rec.isKey() {
			if p.OIDC.ServiceGrant.ClientAuth != types.ServiceGrantClientAuthPrivateKeyJWT {
				return rec, errServiceGrantAuthMismatch
			}
			var err error
			if keyID, err = settledServiceGrantKeyMeta(rec, promote, &next); err != nil {
				return rec, err
			}
		}
		if promote {
			if datesErr = s.putServiceGrantSecretMeta(ctx, p.UID, next); datesErr != nil {
				return rec, datesErr
			}
			datesMoved = true
			if rec.isKey() {
				rec.PrivateKey, rec.CertificatePEM, rec.KeyID, rec.Alg, rec.X5TS256 =
					rec.StagedPrivateKey, rec.StagedCertificatePEM, rec.StagedKeyID, rec.StagedAlg, rec.StagedX5TS256
			} else {
				rec.ClientSecret = rec.StagedClientSecret
			}
		}
		rec.StagedClientSecret = ""
		rec.StagedPrivateKey, rec.StagedCertificatePEM, rec.StagedKeyID, rec.StagedAlg, rec.StagedX5TS256 = "", "", "", "", ""
		return rec, nil
	})
	switch {
	case errors.Is(err, errServiceGrantNothingStaged) || errors.Is(err, errServiceGrantNoRecord):
		if meta.StagedAt != nil || meta.StagedValidUntil != nil {
			// The dates outlived their staged secret (a record written whole by an older server drops it).
			_ = s.putServiceGrantSecretMeta(ctx, p.UID, store.ServiceGrantSecretMeta{ValidUntil: meta.ValidUntil, Key: meta.Key})
		}
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantNothingStaged, mpServiceGrantNothingStaged)
		return
	case errors.Is(err, errServiceGrantAuthMismatch):
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantClientAuthMismatch, mpServiceGrantStagedKeyKept)
		return
	case datesErr != nil:
		// Neither the dates nor the record changed.
		s.auditServiceGrantSecret(ctx, r, "model_provider.service_grant.secret_write", p, "failure",
			withServiceGrantFields(map[string]any{"operation": op, "dates": "failed"}, serviceGrantKeyAudit(keyID)))
		writeServerError(w, r, "record the service grant secret's dates", datesErr)
		return
	case err != nil:
		if datesMoved {
			s.auditServiceGrantSecret(ctx, r, "model_provider.service_grant.secret_write", p, "failure",
				withServiceGrantFields(map[string]any{"operation": op, "dates": "moved"}, serviceGrantKeyAudit(keyID)))
		}
		writeServerError(w, r, op+" the staged service grant secret", err)
		return
	}
	if promote {
		s.dropServiceGrantCache(p.UID)
		// The dates were written before the record, so only the audit row is left.
		s.auditServiceGrantSecret(ctx, r, "model_provider.service_grant.secret_write", p, "success",
			withServiceGrantFields(map[string]any{"operation": op}, serviceGrantKeyAudit(keyID)))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.finishServiceGrantSecretWrite(w, r, p, next, op, nil, false, serviceGrantKeyAudit(keyID), nil)
}

// putServiceGrantSecretMeta replaces the dates kept beside uid's record; a store without grants keeps none.
func (s *Server) putServiceGrantSecretMeta(ctx context.Context, uid string, meta store.ServiceGrantSecretMeta) error {
	gs, ok := s.serviceGrantStore()
	if !ok {
		return nil
	}
	return gs.PutServiceGrantSecretMeta(ctx, uid, meta)
}

// utcTimePtr is t in UTC, or nil.
func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// handleDeleteServiceGrantSecret deletes the record and retires every value masked for it.
//
//	DELETE /api/v1/model-providers/{id}/service-grant/secret
func (s *Server) handleDeleteServiceGrantSecret(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	p, _, ok := s.serviceGrantRouteRow(w, r, chi.URLParam(r, "id"), false)
	if !ok {
		return
	}
	// Only the record this request observed is deleted: a replacement written between the read and the delete
	// carries another revision and stays.
	name := serviceGrantSecretName(p.UID)
	rev, revOK, err := s.serviceGrantRevision(r.Context(), name)
	switch {
	case err != nil:
		writeErrorReason(w, http.StatusServiceUnavailable, reasonServiceGrantUnavailable, mpServiceGrantSecretUnreadable)
		return
	case !revOK:
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantCleanupUnsupported, mpServiceGrantSecretUnsupported)
		return
	}
	if err := s.deleteServiceGrantRecord(r.Context(), name, &rev); errors.Is(err, secretstore.ErrRevisionChanged) {
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantSecretChanged, mpServiceGrantSecretChanged)
		return
	} else if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonServiceGrantUnavailable, mpServiceGrantSecretUnreadable)
		return
	}
	s.auditServiceGrantSecret(r.Context(), r, "model_provider.service_grant.secret_delete", p, "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

// auditServiceGrantSecret writes one of the two secret-route actions: the provider id and uid, the client id and
// the hosts of the destination, never the value.
func (s *Server) auditServiceGrantSecret(ctx context.Context, r *http.Request, action string, p types.ModelProvider, outcome string, extra map[string]any) {
	g := p.OIDC.ServiceGrant
	data := map[string]any{"provider": p.ID, "provider_uid": p.UID, "client_id": g.ClientID,
		"token_host": gatewayHost(g.TokenURL), "base_host": gatewayHost(p.BaseURL)}
	for k, v := range extra {
		data[k] = v
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, p.ID, outcome, mustJSON(data)))
}

// handleDeleteServiceGrant removes a row's grant and, after the commit, its secret record. 409 when it has none.
//
//	DELETE /api/v1/model-providers/{id}/service-grant
func (s *Server) handleDeleteServiceGrant(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	target, _, ok := s.serviceGrantRouteRow(w, r, id, false)
	if !ok {
		return
	}
	existing, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	block := withoutServiceGrant(existing.ModelProviders, id)
	plan, refusal, err := s.planServiceGrantWrite(ctx, existing.ModelProviders, block, true, cleanupReasonGrantRemoved, target.UID)
	if refusal.write(w) {
		return
	}
	if err != nil {
		writeServerError(w, r, "plan the service grant removal", err)
		return
	}
	candidate := existing
	candidate.ModelProviders = block
	saved, err := s.putSiteConfigGrants(ctx, candidate, plan.change)
	if writeSiteConfigSaveError(w, r, err) {
		return
	}
	warnings, cleanup := s.finishServiceGrantWrite(ctx, plan, nil)
	datum := modelProviderAuditData(storedModelProviders(existing), storedModelProviders(saved))
	datum["service_grant_removed"] = []string{id}
	if cleanup != "" {
		datum["secret_cleanup"] = cleanup
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"model_provider.write", "model_providers", "success", mustJSON(datum)))
	if len(warnings) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"model_provider_warnings": warnings})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// withoutServiceGrant is a copy of block with the grant of provider id removed and every other row as it was.
func withoutServiceGrant(block *types.ModelProviders, id string) *types.ModelProviders {
	if block == nil {
		return nil
	}
	out := *block
	out.Providers = append([]types.ModelProvider(nil), block.Providers...)
	for i := range out.Providers {
		if out.Providers[i].ID == id && out.Providers[i].OIDC != nil {
			o := *out.Providers[i].OIDC
			o.ServiceGrant = nil
			out.Providers[i].OIDC = &o
		}
	}
	return &out
}

// serviceGrantReadFields are GET /model-providers' service_grants and service_grant_cleanups.
func (s *Server) serviceGrantReadFields(ctx context.Context, block *types.ModelProviders) (map[string]types.ServiceGrantStatus, []types.ServiceGrantCleanup, error) {
	var doc store.ServiceGrantDoc
	gs, ok := s.serviceGrantStore()
	if ok {
		var err error
		if doc, err = gs.ServiceGrantDoc(ctx); err != nil {
			return nil, nil, err
		}
	}
	grants, err := s.serviceGrantStatuses(ctx, block, doc.SecretMeta)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return grants, nil, nil
	}
	var cleanups []types.ServiceGrantCleanup
	for _, uid := range sortedCleanupUIDs(doc.Cleanups) {
		c := doc.Cleanups[uid]
		cleanups = append(cleanups, types.ServiceGrantCleanup{
			UID: uid, ProviderID: c.ProviderID, Reason: c.Reason, Since: c.Since, ClientSecretRef: serviceGrantSecretName(uid),
		})
	}
	return grants, cleanups, nil
}
