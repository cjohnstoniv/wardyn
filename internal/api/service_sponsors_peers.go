// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// serviceSponsorsFloor is the first release that knows a service identity's co-sponsors: it lists, mints for and
// judges a co-sponsor's tokens, and moves a hand-over past the co-sponsor rows. An earlier replica treats a
// co-sponsor as nobody, so while one is connected a co-sponsor is not added, mints no token and confirms no trust.
// A removal only narrows the set, and an earlier release honours revoked_at and the moved sponsor, so it is not
// checked.
const serviceSponsorsFloor = "0.12.0-rc.1"

// serviceSponsorsPeerTooOldMsg is the body of every service_identity_sponsors_peer_too_old refusal. It names no
// replica, release or database label: those go to the server's log only.
const serviceSponsorsPeerTooOldMsg = "An older or unidentified server is connected to the database, so no co-sponsor is added and no co-sponsor mints a token or confirms a trust; ask an administrator"

// refuseServiceSponsorsPeers writes the refusal of serviceSponsorsPeerRefusal and reports whether it did.
func (s *Server) refuseServiceSponsorsPeers(w http.ResponseWriter, r *http.Request) bool {
	write, refused := s.serviceSponsorsPeerRefusal(r)
	if refused {
		write(w)
	}
	return refused
}

// serviceSponsorsPeerRefusal refuses while a database session may be a replica older than serviceSponsorsFloor, and
// when the sessions cannot be read. When it refuses, write answers the request, so an approval can hold the same
// refusal in a govRefusal. As the other peer guards do, it sees only the replicas connected at that moment.
func (s *Server) serviceSponsorsPeerRefusal(r *http.Request) (write func(w http.ResponseWriter), refused bool) {
	var (
		sessions []store.DBClientSession
		err      = errors.New("the store cannot list database sessions")
	)
	if rd, ok := s.cfg.Store.(store.DBClientSessionReader); ok {
		sessions, err = rd.DBClientSessions(r.Context())
	}
	if err != nil {
		slog.WarnContext(r.Context(), "api: co-sponsor write refused: the database sessions could not be read", slog.Any("err", err))
		return func(w http.ResponseWriter) {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonServiceIdentitySponsorsPeersUnreadable,
				"No co-sponsor is added, and none mints a token or confirms a trust, while the releases of the other servers cannot be read; try again")
		}, true
	}
	if detail, stale := stalePeerBelow(sessions, serviceSponsorsFloor); stale {
		slog.WarnContext(r.Context(), "api: co-sponsor write refused: "+detail+": a release before "+serviceSponsorsFloor+
			" does not know co-sponsors. Finish the upgrade, or close a session that is not a replica")
		return func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "60")
			writeErrorReason(w, http.StatusServiceUnavailable, reasonServiceIdentitySponsorsPeerTooOld, serviceSponsorsPeerTooOldMsg)
		}, true
	}
	return nil, false
}
