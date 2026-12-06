// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantScopeRefusal is the 403 body an assistant token gets on any route outside its allow-list.
const assistantScopeRefusal = "An assistant token cannot reach this action" // PROPOSED

// assistantTokenDefaultTTL is the lifetime of an assistant token minted with no TTL; assistantTokenMaxTTL is
// the longest one, or the deployment's cap when that is lower.
const (
	assistantTokenDefaultTTL = 7 * 24 * time.Hour // PROPOSED
	assistantTokenMaxTTL     = 30 * 24 * time.Hour
)

// assistantAllowed is the whole of what an assistant token may reach, keyed as chi reports a matched route:
// "METHOD pattern". Anything not here, including any route added later, answers 403 assistant_scope. The tool
// list and one tool call are the person-token tool routes; GET /me/assistant is the person's availability.
var assistantAllowed = map[string]bool{
	"GET /api/v1/assistant/tools":         true,
	"POST /api/v1/assistant/tools/{name}": true,
	"GET /api/v1/me/assistant":            true,
}

// assistantToolRoute is the route whose {name} is checked: a tool name holds letters, digits, "_" and
// "-" (the tools narrowing_check and build_files hold "_"). The relay's own pattern guards the list itself.
const assistantToolRoute = "POST /api/v1/assistant/tools/{name}"

var assistantToolNameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// assistantTokenScope decides whether an assistant token's request is on the allow-list: the route is on the
// list, a tool name has the name shape, and the path was sent with no percent-encoding at all. When it is not,
// the decision is the 403 to answer; r must carry the route context.
func assistantTokenScope(r *http.Request) (authz.Decision, bool) {
	deny := authz.Deny(authz.ReasonAssistantScope, r.URL.Path, assistantScopeRefusal)
	rctx := chi.RouteContext(r.Context())
	if rctx == nil || !assistantAllowed[r.Method+" "+rctx.RoutePattern()] {
		return deny, false
	}
	if r.URL.RawPath != "" {
		return deny, false
	}
	if r.Method+" "+rctx.RoutePattern() == assistantToolRoute && !assistantToolNameShape.MatchString(chi.URLParam(r, "name")) {
		return deny, false
	}
	return authz.Decision{}, true
}

// assistantScopeHolds is the allow-list check as apiTokenAuth runs it, after the token's person is published on
// r: it answers the refusal and records it as that person's, and reports whether the request may go on.
func (s *Server) assistantScopeHolds(w http.ResponseWriter, r *http.Request) bool {
	d, ok := assistantTokenScope(r)
	if ok {
		return true
	}
	writeErrorReason(w, d.Status, string(d.Reason), d.Sentence)
	if !assistantHealthProbe(r) {
		s.recordRefusal(r.Context(), r, d)
	}
	return false
}

// assistantHealthProbe reports whether r is /healthz asking whether its bearer is signed in (healthzSignedIn).
// That answer reaches no caller, which gets the anonymous body, so a probe that carries an assistant token is not
// a refusal worth a row: one per probe would flood the audit log.
func assistantHealthProbe(r *http.Request) bool {
	rctx := chi.RouteContext(r.Context())
	return r.Method == http.MethodGet && rctx != nil && rctx.RoutePattern() == "/healthz"
}

// apiTokenPersonKind is the kind of a mint by a signed-in person: assistant is accepted here and only here,
// and any other kind goes to apiTokenMintKind, which the service identity mint shares and which refuses it.
func apiTokenPersonKind(w http.ResponseWriter, raw string) (string, bool) {
	if raw == types.APITokenKindAssistant {
		return raw, true
	}
	return apiTokenMintKind(w, raw)
}

// assistantTokenLifetime resolves an assistant token's lifetime, as serviceTokenLifetime does a service
// token's: always an expiry, 7 days when none is asked for, at most 30 days or the deployment's cap when that
// is lower. The second result is the lifetime asked for when it was cut down, 0 when it was not.
func (s *Server) assistantTokenLifetime(w http.ResponseWriter, requested int64) (life, clampedFrom time.Duration, ok bool) {
	if requested < 0 || requested > apiTokenMaxTTLSeconds {
		writeErrorReason(w, http.StatusBadRequest, reasonAPITokenTTLInvalid, "ttl_seconds: must be between 0 and a hundred years")
		return 0, 0, false
	}
	limit := assistantTokenMaxTTL
	if c := s.cfg.APITokenMaxTTL; c > 0 && c < limit {
		limit = c
	}
	life = time.Duration(requested) * time.Second
	switch {
	case life == 0:
		return min(assistantTokenDefaultTTL, limit), 0, true
	case life > limit:
		return limit, life, true
	}
	return life, 0, true
}
