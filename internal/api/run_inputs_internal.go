// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	runInputSweepEvery = time.Minute
	runInputSweepBatch = 500
)

// ownRunInputToken is the run token's claims when its run is the path's {runID}: the cross-run guard of both
// internal routes. A token for another run is a 403 and, on the bytes route, a denied run.input.fetch row.
func (s *Server) ownRunInputToken(w http.ResponseWriter, r *http.Request, audited bool) (uuid.UUID, bool) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return uuid.Nil, false
	}
	if claims.RunID.String() != chi.URLParam(r, "runID") {
		if audited {
			s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID, "run.input.fetch",
				canonicalInputTarget(chi.URLParam(r, "inputID")), "denied", mustJSON(map[string]any{"reason": "other_run"})))
		}
		writeErrorReason(w, http.StatusForbidden, reasonRunIDMismatch, "run id mismatch")
		return uuid.Nil, false
	}
	return claims.RunID, true
}

// invalidInputTarget is the audit target of a denied fetch whose input id did not parse.
const invalidInputTarget = "invalid"

// canonicalInputTarget is the audit target for a fetch: the input's id re-rendered from its parse, never the caller's
// path text, and a fixed word for text that is no id.
func canonicalInputTarget(raw string) string {
	if id, err := uuid.Parse(raw); err == nil {
		return id.String()
	}
	return invalidInputTarget
}

// handleInternalRunInputs serves GET /internal/run-inputs/{runID}: one tab-separated line per input, ordered by id:
// id, size, sha256, name. The name is the last column and the only free text.
func (s *Server) handleInternalRunInputs(w http.ResponseWriter, r *http.Request) {
	runID, ok := s.ownRunInputToken(w, r, false)
	if !ok {
		return
	}
	ris, ok := s.runInputStore()
	if !ok {
		writeErrorReason(w, http.StatusNotFound, reasonRunInputNotFound, "no such run input")
		return
	}
	rows, err := ris.ListRunInputs(r.Context(), runID)
	if err != nil {
		writeServerError(w, r, "list run inputs", err)
		return
	}
	var b strings.Builder
	for _, in := range rows {
		b.WriteString(in.ID.String() + "\t" + strconv.FormatInt(in.Size, 10) + "\t" + in.SHA256 + "\t" + in.Name + "\n")
	}
	w.Header().Set("Content-Type", "text/tab-separated-values")
	_, _ = w.Write([]byte(b.String())) //nolint:errcheck // the proxy that asked has gone
}

// handleInternalRunInput serves GET /internal/run-inputs/{runID}/{inputID}: the input's bytes, to its own run only.
func (s *Server) handleInternalRunInput(w http.ResponseWriter, r *http.Request) {
	runID, ok := s.ownRunInputToken(w, r, true)
	if !ok {
		return
	}
	claims, _ := claimsFromContext(r) //nolint:errcheck // ownRunInputToken has just read them
	inputID, err := uuid.Parse(chi.URLParam(r, "inputID"))
	var in store.RunInput
	var data []byte
	ris, have := s.runInputStore()
	if err == nil && have {
		in, data, err = ris.ReadRunInput(r.Context(), runID, inputID)
	} else {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		s.recordAudit(r.Context(), s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, "run.input.fetch",
			canonicalInputTarget(chi.URLParam(r, "inputID")), "denied", mustJSON(map[string]any{"reason": "not_found"})))
		writeErrorReason(w, http.StatusNotFound, reasonRunInputNotFound, "no such run input")
		return
	}
	if err != nil {
		writeServerError(w, r, "read run input", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, "run.input.fetch",
		inputID.String(), "success", mustJSON(map[string]any{"input_id": inputID, "size": in.Size})))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data) //nolint:errcheck // the proxy that asked has gone
}

// runInputSweeper deletes spent run inputs every runInputSweepEvery until ctx ends: an unbound row past its
// expiry, and a bound row once its run is terminal.
func (s *Server) runInputSweeper(ctx context.Context) {
	ris, ok := s.runInputStore()
	if !ok {
		return
	}
	tick := time.NewTicker(runInputSweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.sweepRunInputs(ctx, ris)
		}
	}
}

func (s *Server) sweepRunInputs(ctx context.Context, ris store.RunInputStore) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "wardynd: PANIC in the run input sweep (contained; the next tick tries again)", slog.Any("panic", r))
		}
	}()
	unbound, bound, err := ris.DeleteSpentRunInputs(ctx, runInputSweepBatch)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: run input sweep", slog.Any("err", err))
		return
	}
	if unbound > 0 || bound > 0 {
		s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "system", "run.input.expire", "run_inputs", "success",
			mustJSON(map[string]any{"unbound": unbound, "bound": bound})))
	}
}
