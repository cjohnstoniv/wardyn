// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// apiRunsScopeFloor is the first release whose token check knows the api_runs kind and holds it to its route list
// and its trust (serviceTokenAuth). A replica of an earlier release takes an api_runs token as an ordinary service
// token, which reaches kill, workloads and every run of the service, and that release cannot be changed: refusing
// the exchange and the trust create while one is connected is the only lever. The release notes keep the delete of
// the api_runs trusts and the wait of one token lifetime (apiRunsTokenMaxLife) before any rollback below this
// release, because a token already minted is read by the older server as an ordinary one until it expires.
const apiRunsScopeFloor = "0.12.0-rc.1"

// apiRunsPeerTooOldMsg is the body of every inbound_api_runs_peer_too_old refusal. It names no replica, release or
// database label: those go to the server's log only.
const apiRunsPeerTooOldMsg = "An older or unidentified server is connected to the database, so no api_runs token or trust is made; ask an administrator"

// refuseAPIRunsPeers refuses an api_runs trust create or exchange while a database session may be a replica that
// does not hold the token to its scope, and when the sessions cannot be read. It writes its own refusal and returns
// true once it has. As refuseAssistantMintPeers does, it sees only the replicas connected at that moment.
func (s *Server) refuseAPIRunsPeers(w http.ResponseWriter, r *http.Request) bool {
	write, refused := s.apiRunsPeerRefusal(r)
	if refused {
		write(w)
	}
	return refused
}

// apiRunsPeerRefusal is refuseAPIRunsPeers' check without the write: when it refuses, write answers the request,
// so an approval can hold the same refusal in a govRefusal.
func (s *Server) apiRunsPeerRefusal(r *http.Request) (write func(w http.ResponseWriter), refused bool) {
	var (
		sessions []store.DBClientSession
		err      = errors.New("the store cannot list database sessions")
	)
	if rd, ok := s.cfg.Store.(store.DBClientSessionReader); ok {
		sessions, err = rd.DBClientSessions(r.Context())
	}
	if err != nil {
		slog.WarnContext(r.Context(), "api: api_runs refused: the database sessions could not be read", slog.Any("err", err))
		return func(w http.ResponseWriter) {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonInboundAPIRunsPeersUnreadable,
				"No api_runs token or trust is made while the releases of the other servers cannot be read; try again")
		}, true
	}
	if detail, stale := stalePeerBelow(sessions, apiRunsScopeFloor); stale {
		slog.WarnContext(r.Context(), "api: api_runs refused: "+detail+": a release before "+apiRunsScopeFloor+
			" accepts an api_runs token as an ordinary service token. Finish the upgrade, or close a session that is not a replica")
		return func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "60")
			writeErrorReason(w, http.StatusServiceUnavailable, reasonInboundAPIRunsPeerTooOld, apiRunsPeerTooOldMsg)
		}, true
	}
	return nil, false
}
