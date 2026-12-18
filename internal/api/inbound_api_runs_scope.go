// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// apiRunsAllowed is the whole of what an api_runs token may reach, keyed as serviceAllowed is. Each is also in
// serviceAllowed; no kill, no PATCH, no list and no workloads. GET /audit is the run's own rows, which `wardyn run
// --wait` reads for the exit code, and GET /me is the token's own identity.
var apiRunsAllowed = map[string]bool{
	"POST /api/v1/runs":                   true,
	"POST /api/v1/runs/preflight":         true,
	"POST /api/v1/run-inputs":             true,
	"GET /api/v1/runs/{id}":               true,
	"GET /api/v1/runs/{id}/events":        true,
	"GET /api/v1/runs/{id}/output":        true,
	"GET /api/v1/runs/{id}/output/stream": true,
	"GET /api/v1/audit":                   true,
	"GET /api/v1/me":                      true,
}

// apiRunsTrustCtxKey carries the inbound trust an api_runs token was exchanged under.
type apiRunsTrustCtxKey struct{}

// withAPIRunsTrust records trust, the inbound trust an api_runs token was exchanged under, on ctx.
func withAPIRunsTrust(ctx context.Context, trust uuid.UUID) context.Context {
	return context.WithValue(ctx, apiRunsTrustCtxKey{}, trust)
}

// apiRunsTrustFrom is the trust withAPIRunsTrust recorded, and false for any other request.
func apiRunsTrustFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(apiRunsTrustCtxKey{}).(uuid.UUID)
	return id, ok
}

// apiRunsTrustOf is the trust a run created on ctx is recorded under: nil unless an api_runs token made the request.
func apiRunsTrustOf(ctx context.Context) *uuid.UUID {
	if id, ok := apiRunsTrustFrom(ctx); ok {
		return &id
	}
	return nil
}

// apiRunsReach is whether run is within an api_runs token's reach: always for any other request, and for an
// api_runs token only a run created through its own trust.
func apiRunsReach(r *http.Request, run types.AgentRun) bool {
	trust, ok := apiRunsTrustFrom(r.Context())
	return !ok || (run.CreatedViaTrust != nil && *run.CreatedViaTrust == trust)
}

// apiRunsTokenScope holds an api_runs token to apiRunsAllowed and puts its trust on the request. The trust is the
// one the exchange recorded for the token; a token with no such record is refused as a route out of scope, and a
// store failure is the 503 verifyServiceToken answers.
func (s *Server) apiRunsTokenScope(w http.ResponseWriter, r *http.Request, t types.APIToken) (*http.Request, bool) {
	if rctx := chi.RouteContext(r.Context()); rctx == nil || !apiRunsAllowed[r.Method+" "+rctx.RoutePattern()] {
		s.refuseServiceScope(w, r)
		return r, false
	}
	its, ok := inboundTrustStore(s)
	if !ok {
		s.refuseServiceScope(w, r)
		return r, false
	}
	trust, err := its.ExchangedTokenTrust(r.Context(), t.ID)
	if errors.Is(err, store.ErrNotFound) {
		s.refuseServiceScope(w, r)
		return r, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "api: api_runs token trust lookup failed; this token could not be authenticated", "error", err, "path", r.URL.Path)
		s.metrics.authStoreErrorInc()
		writeErrorReason(w, http.StatusServiceUnavailable, reasonTokenLookupUnavailable, "api token lookup failed")
		return r, false
	}
	return r.WithContext(withAPIRunsTrust(r.Context(), trust)), true
}
