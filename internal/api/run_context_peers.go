// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// runContextFloor is the first release that keeps a run's client and environment and clears both in a person's
// run-text erasure, whose erasure sweep also lists the runs it marked (store.PG.RunsOwingErasure). An earlier
// replica's erasure leaves both on the run, and the sweep never lists the runs that replica erased, so while one is
// connected no run is given either: the create is refused, never stored without them.
const runContextFloor = "0.12.0-rc.1"

// runContextPeerTooOldMsg is the body of every run_context_peer_too_old refusal. It names no replica, release or
// database label: those go to the server's log only.
const runContextPeerTooOldMsg = "An older or unidentified server is connected to the database, so no run is given a client or environment until the upgrade finishes; launch without them, or try again later"

// runContextPeerRefusal refuses a run that carries a client or an environment (clientLabel, environment, as the
// request names them) while a database session may be a replica older than runContextFloor, and when the sessions
// cannot be read. A run that carries neither is never refused. When it refuses, write answers the request. As the
// other peer guards do, it sees only the replicas connected at that moment.
func (s *Server) runContextPeerRefusal(ctx context.Context, clientLabel, environment string) (write func(w http.ResponseWriter), refused bool) {
	if runContextValue(clientLabel) == "" && runContextValue(environment) == "" {
		return nil, false
	}
	var (
		sessions []store.DBClientSession
		err      = errors.New("the store cannot list database sessions")
	)
	if rd, ok := s.cfg.Store.(store.DBClientSessionReader); ok {
		sessions, err = rd.DBClientSessions(ctx)
	}
	if err != nil {
		slog.WarnContext(ctx, "api: a run's client and environment refused: the database sessions could not be read", slog.Any("err", err))
		return func(w http.ResponseWriter) {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunContextPeersUnreadable,
				"No run is given a client or environment while the releases of the other servers cannot be read; try again")
		}, true
	}
	if detail, stale := stalePeerBelow(sessions, runContextFloor); stale {
		slog.WarnContext(ctx, "api: a run's client and environment refused: "+detail+": a release before "+runContextFloor+
			" does not erase them. Finish the upgrade, or close a session that is not a replica")
		return func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "60")
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunContextPeerTooOld, runContextPeerTooOldMsg)
		}, true
	}
	return nil, false
}
