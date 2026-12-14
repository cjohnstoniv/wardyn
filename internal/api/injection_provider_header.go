// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	providerHeaderNotRecorded = "A model gateway's header from the secret store is injected only through the grant Wardyn authors when a " +
		"run launches on that provider; this grant carries no such record"
	providerHeaderChanged = "This run's model provider was removed, turned off, re-pointed or changed after the run started, " +
		"so its gateway header is no longer injected"
	providerHeaderBoundary = "The Wardyn boundary does not allow this gateway header from the secret store, so it is not injected"
	providerHeaderAbsent   = "The value of this run's gateway header is not stored for its present address; an administrator stores it again"
)

// resolveProviderHeaderInjection is the arm of handleInternalInjection for a secret-backed extra header's grant
// (types.ProviderHeaderSecretPrefix). handled=false means the grant names another secret.
//
// It resolves only a grant dispatch authored (authorProviderHeaderGrants), and trusts the live provider row, never the
// grant, for where the value goes. In order, each miss failing closed with a secret.read failure row: (1) the grant's
// snapshot names this exact secret, its header and source; (2) its owner is the run token's subject; (3) the live row
// is the run's provider for the grant's harness, on, serving it, declaring the header with the same source, and the
// key grant's scope still holds (providerKeyScopeHolds); (4) host, header and format are the live row's; (5) the
// Wardyn boundary allows the header on base_url's host and every alias host (absent allows none); (6) the stored record was written for the live row's
// address, alias hosts and header; (7) the value is registered for masking before it is answered. The answer lasts
// providerKeyRecheck, so a rotation, a delete or any of the above changing reaches a running run within that window.
// run is the one the withheld check read on this delivery (mintInjectionGrant); nil is a run it could not read.
func (s *Server) resolveProviderHeaderInjection(w http.ResponseWriter, r *http.Request,
	claims *identity.Claims, minted broker.Minted, grantID uuid.UUID, run *types.AgentRun,
) bool {
	name := minted.Injection.SecretName
	if !strings.HasPrefix(name, types.ProviderHeaderSecretPrefix) {
		return false
	}
	ctx := r.Context()
	rctx, row := secretstore.SiteAudited(ctx)
	fail := func(status int, reason, body string) bool {
		s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
			"secret.read", name, "failure", mustJSON(withStoreRow(map[string]any{"reason": reason, "grant_id": grantID, "source": "provider_header"}, row))))
		writeErrorReason(w, status, reason, body)
		return true
	}
	var rec providerGrantSnapshot
	found, gerr := s.grantSnapshot(ctx, claims.RunID, grantID, &rec)
	if gerr != nil {
		return fail(http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable)
	}
	if !found || !serviceGrantUIDPattern.MatchString(rec.ProviderUID) || rec.Header == "" ||
		rec.HeaderSource != types.ProviderHeaderSecretShared ||
		name != providerHeaderSecretName(rec.ProviderUID, providerHeaderPartOrg, rec.Header) {
		return fail(http.StatusForbidden, "missing_scope_snapshot", providerHeaderNotRecorded)
	}
	if rec.OwnerSubject == "" || rec.OwnerSubject != claims.Sub {
		return fail(http.StatusForbidden, "owner_mismatch", providerKeyNotOwn)
	}
	if run == nil {
		return fail(http.StatusServiceUnavailable, "run_unreadable", providerKeyRecordUnreadable)
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "providers_unreadable", providerKeyRecordUnreadable)
	}
	harness, providerID, launched, err := s.sinkHarnessProvider(ctx, *run, rec.Harness)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "run_unreadable", providerKeyRecordUnreadable)
	}
	p, found := modelProviderByID(sc.ModelProviders, providerID)
	if !launched || !found || p.UID != rec.ProviderUID || p.Disabled || !p.Serves(harness) {
		return fail(http.StatusForbidden, "provider_changed", providerHeaderChanged)
	}
	h, declared := declaredSecretHeader(p, rec.Header, rec.HeaderSource)
	if !declared || !providerKeyScopeHolds(rec, p) {
		return fail(http.StatusForbidden, "provider_changed", providerHeaderChanged)
	}
	// The key lane's host, for a row that signs people in too (its credential is the -oidc sign-in), as that arm reads it.
	lane, ok := providerKeyLaneFor(p, harness)
	host := lane.host
	if !ok || !hostEqual(minted.Injection.Host, host) || minted.Injection.Header != h.Name || minted.Injection.Format != "%s" {
		return fail(http.StatusForbidden, "provider_changed", providerHeaderChanged)
	}
	b, err := s.governanceBoundary(ctx)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "boundary_unreadable", providerKeyRecordUnreadable)
	}
	if !secretHeaderCoversAll(b.Spec.ProviderSecretHeaders, providerSecretHeaderHosts(p), h.Name, h.Secret) {
		return fail(http.StatusForbidden, reasonBoundarySecretHeader, providerHeaderBoundary)
	}
	raw, err := s.cfg.Secrets.For("").Get(rctx, name)
	switch {
	case errors.Is(err, secretstore.ErrNotFound):
		return fail(http.StatusFailedDependency, "header_value_absent", providerHeaderAbsent)
	case err != nil:
		return fail(providerStoreReadRefusal(name, err))
	}
	stored, ok := parseProviderHeaderRecord(raw)
	if !ok || !stored.destinationMatches(p, h.Name) {
		return fail(http.StatusFailedDependency, "header_value_absent", providerHeaderAbsent)
	}
	if s.refuseUnmasked(w, r, claims, "injection.resolve", []byte(stored.Value)) {
		return true
	}
	s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"secret.read", name, "success", mustJSON(withStoreRow(map[string]any{
			"purpose": "proxy-injection", "grant_id": grantID, "jti": minted.JTI, "source": "provider_header",
			"owner": rec.OwnerSubject, "provider": p.ID, "provider_uid": rec.ProviderUID, "header": h.Name, "header_source": h.Secret,
		}, row))))
	writeJSON(w, http.StatusOK, injectionResponse{
		Host: host, Header: h.Name, Value: stored.Value, JTI: minted.JTI,
		ExpiresAt: time.Now().Add(providerKeyRecheck).UnixMilli(),
	})
	return true
}
