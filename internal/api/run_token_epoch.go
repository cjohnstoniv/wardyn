// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The production store reports a local operator's containment to the pause doors.
var _ runLocallyContainedReader = store.PG{}

// epochExemptDoors are the internal doors a run token from before a stopped pause may still reach, by exact method
// and path: egress decision rows, the activity stamp and the proxy's load report. Each is telemetry, and the
// stopped pause's proxy is ended before the cut. Every other door behind internalAuth refuses such a token.
var epochExemptDoors = map[string]bool{
	http.MethodPost + " " + InternalPathPrefix + "decisions":    true,
	http.MethodPost + " " + InternalPathPrefix + "activity":     true,
	http.MethodPost + " " + InternalPathPrefix + "proxy/loaded": true,
}

// refusePriorEpochToken answers a run token from before the run's last stopped pause with 401, at every internal
// door but the exempt ones, and reports whether it answered. A run is bound once any stopped pause cut its lineage;
// a bound run accepts only its current lineage's tokens. A path with an escaped spelling is never exempt, since the
// router reads the escaped form. A store that cannot record a cut has none, so it binds no run.
func (s *Server) refusePriorEpochToken(w http.ResponseWriter, r *http.Request, claims *identity.Claims) bool {
	if r.URL.RawPath == "" && epochExemptDoors[r.Method+" "+r.URL.Path] {
		return false
	}
	es, ok := s.cfg.Store.(store.RunTokenEpoch)
	if !ok {
		return false
	}
	bound, jti, prev, err := es.RunTokenLineage(r.Context(), claims.RunID)
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonRunTokenEpochUnreadable, loggedMsg(r.Context(), "read the run's token lineage", err))
		return true
	}
	if !bound || (claims.JTI != "" && (claims.JTI == jti || claims.JTI == prev)) {
		return false
	}
	s.auditAuthFailedAs(r, internalAuthActor, reasonRunTokenPriorEpoch)
	writeErrorReason(w, http.StatusUnauthorized, reasonRunTokenPriorEpoch,
		"run token is from before the run's last stopped pause; the resumed run has a new one")
	return true
}

// refuseStoppedRenew answers a renewal on a stopped pause whose generation's lineage is not cut yet with a retryable
// 503 that mints nothing, and reports whether it answered. That window is the stop's flush and end, when only the
// stopped generation's own proxy can renew, and it keeps its token on a 5xx. Once the generation is cut, a renewal
// that reached here passed the door gate, so it holds the lineage re-opened after the cut, and is served. A resuming
// row is never refused.
func (s *Server) refuseStoppedRenew(w http.ResponseWriter, r *http.Request, claims *identity.Claims, run types.AgentRun) bool {
	if run.PausedReason != types.PauseStopped {
		return false
	}
	cut := false
	if es, ok := s.cfg.Store.(store.RunTokenEpoch); ok {
		var err error
		if cut, err = es.PauseGenCut(r.Context(), run.ID, pauseGen(run)); err != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunTokenEpochUnreadable, loggedMsg(r.Context(), "read the run's pause revoke", err))
			return true
		}
	}
	if cut {
		return false
	}
	s.auditRenewDenied(r, claims, "run_paused_stopped")
	writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewPaused, "the run is paused with its agent stopped; retry the renewal")
	return true
}
