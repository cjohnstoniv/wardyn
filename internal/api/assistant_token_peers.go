// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// assistantScopeFloor is the first release whose token check knows the assistant kind and holds it to its
// allow-list (apiTokenAuth's assistantScopeHolds, apitokens.go). A replica of an earlier release tells only inbound from
// other kinds, so it takes an assistant token as an ordinary API token with its owner's whole role, and that
// release cannot be changed: refusing the mint while one is live is the only lever.
const assistantScopeFloor = "0.11.0-rc.7"

// refuseAssistantMintPeers refuses an assistant token's mint under high availability while a database session may
// be a replica that does not hold the token to its scope, and when the sessions cannot be read. It writes its own
// refusal and returns true once it has. Without WARDYN_HA the single-instance lock keeps any other server off the
// database, so the mint goes on as before. A replica that starts after this check is a rollback, which the release
// notes cover: revoke assistant tokens first.
func (s *Server) refuseAssistantMintPeers(w http.ResponseWriter, r *http.Request) bool {
	if !s.cfg.HA {
		return false
	}
	var (
		sessions []store.DBClientSession
		err      = errors.New("the store cannot list database sessions")
	)
	if rd, ok := s.cfg.Store.(store.DBClientSessionReader); ok {
		sessions, err = rd.DBClientSessions(r.Context())
	}
	if err != nil {
		slog.WarnContext(r.Context(), "api: assistant token mint refused: the database sessions could not be read", slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAssistantTokenPeersUnreadable,
			"No assistant token is minted while the releases of the other replicas cannot be read; try again")
		return true
	}
	if msg, stale := assistantStalePeer(sessions); stale {
		slog.WarnContext(r.Context(), "api: assistant token mint refused: "+msg)
		writeErrorReason(w, http.StatusConflict, reasonAssistantTokenPeerTooOld, msg)
		return true
	}
	return false
}

// assistantStalePeer names the first session that may be a replica of a release before assistantScopeFloor. A
// server label names its release. A label that begins as one but is not, and a session of wardynd's own role whose
// label names no wardynd release (a wardynd before 0.10.2 sets none), count as too old. A subcommand's label and
// another role's client are not replicas.
func assistantStalePeer(sessions []store.DBClientSession) (string, bool) {
	const refused = "No assistant token is minted while "
	const why = ": a release before " + assistantScopeFloor + " accepts it as an ordinary API token. Finish the upgrade, then mint it"
	for _, c := range sessions {
		kind, release, replica := store.ParseDBLabel(c.Label)
		switch {
		case kind == store.DBLabelServer:
			if !releaseAtLeast(release, assistantScopeFloor) {
				return fmt.Sprintf(refused+"replica %s runs %s"+why, replica, release), true
			}
		case kind == store.DBLabelMalformed:
			return fmt.Sprintf(refused+"a replica's database label %q names no release that can be read"+why, c.Label), true
		case kind == store.DBLabelOther && c.SameRole:
			label := strconv.Quote(c.Label)
			if c.LabelNull {
				label = "that cannot be read"
			}
			return fmt.Sprintf(refused+"a database session as this server's role, labelled %s, names no release (a replica before 0.10.2 names none)"+why, label), true
		}
	}
	return "", false
}

// releaseAtLeast reports whether v is floor or a later release, by releaseNewer's order (defaults_changed.go):
// MAJOR.MINOR.PATCH with an optional -rc.N, which sorts before the release itself. A v of any other shape, another
// prerelease included, is not at least anything.
func releaseAtLeast(v, floor string) bool {
	_, ok := parseRelease(v)
	return ok && !releaseNewer(floor, v)
}
