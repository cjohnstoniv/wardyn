// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/lifecycle"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// childRunStatus is the answer of a parent's status read: the child's state and how it ended, nothing else.
type childRunStatus struct {
	ID           uuid.UUID      `json:"id"`
	State        types.RunState `json:"state"`
	ExitCode     *int           `json:"exit_code,omitempty"`
	StatusReason string         `json:"status_reason,omitempty"`
	EndedAt      *time.Time     `json:"ended_at,omitempty"`
}

// childOfToken is the run named by the path's {id} when it is a direct child of the token's run. Every other id,
// a missing run, a grandchild, a sibling or an ancestor, answers the same 404, so a run learns nothing about
// runs that are not its own children.
func (s *Server) childOfToken(w http.ResponseWriter, r *http.Request) (types.AgentRun, *identity.Claims, bool) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return types.AgentRun{}, nil, false
	}
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return types.AgentRun{}, nil, false
	}
	run, err := s.cfg.Store.GetRun(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeServerError(w, r, "read the child run", err)
		return types.AgentRun{}, nil, false
	}
	if err != nil || run.ParentRunID == nil || *run.ParentRunID != claims.RunID {
		writeErrorReason(w, http.StatusNotFound, reasonChildRunNotFound, childRunNotFoundMsg)
		return types.AgentRun{}, nil, false
	}
	return run, claims, true
}

// handleInternalGetChildRun is GET /internal/runs/children/{id}: the state of one of the token's run's children.
func (s *Server) handleInternalGetChildRun(w http.ResponseWriter, r *http.Request) {
	child, _, ok := s.childOfToken(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, childRunStatus{
		ID: child.ID, State: child.State, ExitCode: child.ExitCode, StatusReason: child.StatusReason, EndedAt: child.EndedAt,
	})
}

// handleInternalKillChildRun is POST /internal/runs/children/{id}/kill: the token's run kills one of its children
// by the same cascade as a person's kill, as the agent actor. A child that ended any way but KILLED keeps its
// outcome; a KILLED child's teardown runs again, as for a person's re-kill.
func (s *Server) handleInternalKillChildRun(w http.ResponseWriter, r *http.Request) {
	child, claims, ok := s.childOfToken(w, r)
	if !ok {
		return
	}
	if isTerminalRunState(child.State) && child.State != types.RunKilled {
		writeErrorReason(w, http.StatusConflict, reasonRunKillAlreadyTerminal,
			"run is already terminal (state="+string(child.State)+"); not re-killing")
		return
	}
	// Detached from the request, as handleKillRun's: a kill that began must finish if the caller goes away.
	cascadeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), killCascadeTimeout)
	defer cancel()
	cascadeCtx = withKillConfirm(cascadeCtx, child.State == types.RunKilled)

	applied, killData, serr := s.killLiveRun(cascadeCtx, child, types.ActorAgent, claims.SPIFFEID, false, nil)
	if serr != nil {
		writeServerError(w, r, "update run state", serr)
		return
	}
	if !applied {
		writeErrorReason(w, http.StatusConflict, reasonRunKillStateChanged,
			"run state changed concurrently; not overwriting with KILLED")
		return
	}
	if len(killData) > 0 {
		s.recordAudit(cascadeCtx, s.auditEvent(&child.ID, types.ActorSystem, "wardynd", "run.revoke",
			child.ID.String(), "failure", mustJSON(lifecycle.WithFailedSteps(killData))))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"id":     child.ID,
			"state":  types.RunKilled,
			"errors": slices.Sorted(maps.Keys(killData)), // step names only; the text is in the run.revoke row
			"reason": reasonInternalError,
			"error":  "run marked KILLED but one or more teardown/revocation steps failed; the run may not be fully contained — retry the kill",
		})
		return
	}
	s.writeKillAccepted(cascadeCtx, w, child)
}
