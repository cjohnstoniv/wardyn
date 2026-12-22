// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// assistantScopeFloor is the first release whose token check knows the assistant kind and holds it to its
// allow-list (apiTokenAuth's assistantScopeHolds, apitokens.go). A replica of an earlier release tells only inbound from
// other kinds, so it takes an assistant token as an ordinary API token with its owner's whole role, and that
// release cannot be changed: refusing the mint while one is live is the only lever.
const assistantScopeFloor = "0.11.0-rc.7"

// assistantPeerTooOldMsg is the body of every assistant_token_peer_too_old refusal. It names no replica, release or
// database label: those go to the server's log only, for the administrator the person is sent to.
const assistantPeerTooOldMsg = "An older or unidentified server is connected to the database, so no assistant token is minted; ask an administrator"

// refuseAssistantMintPeers refuses an assistant token's mint while a database session may be a replica that does
// not hold the token to its scope, and when the sessions cannot be read. It writes its own refusal and returns true
// once it has. It runs on every install: a replica started with WARDYN_HA never takes the single-instance lock, so
// that lock does not keep one off the database. It is a check this replica makes when it mints; it cannot stop an
// older replica's own mint, and it cannot see a replica that is not connected at that moment or starts later, which
// is why the release notes keep the upgrade rule and the revoke before a rollback.
func (s *Server) refuseAssistantMintPeers(w http.ResponseWriter, r *http.Request) bool {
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
	if detail, stale := assistantStalePeer(sessions); stale {
		slog.WarnContext(r.Context(), "api: assistant token mint refused: "+detail+": a release before "+assistantScopeFloor+
			" accepts an assistant token as an ordinary API token. Finish the upgrade, or close a session that is not a replica")
		writeErrorReason(w, http.StatusConflict, reasonAssistantTokenPeerTooOld, assistantPeerTooOldMsg)
		return true
	}
	return false
}

// assistantStalePeer is stalePeerBelow at assistantScopeFloor.
func assistantStalePeer(sessions []store.DBClientSession) (string, bool) {
	return stalePeerBelow(sessions, assistantScopeFloor)
}

// stalePeerBelow describes, for the log, the first session that may be a replica of a release before floor. A server
// label names its release, whatever role holds it. A label that begins as one but is not, and a session of wardynd's
// own role with no label, one that cannot be read, or one with "wardyn" in it count as too old: a wardynd before 0.10.2
// sets none, but its operator's DSN or PGAPPNAME can. A subcommand's label, another role's unlabelled client, and a
// client of wardynd's own role whose name is plainly not Wardyn's (a pg_dump or psql under that login) are not judged.
func stalePeerBelow(sessions []store.DBClientSession, floor string) (string, bool) {
	for _, c := range sessions {
		kind, release, replica := store.ParseDBLabel(c.Label)
		switch {
		case kind == store.DBLabelServer:
			if !releaseAtLeast(release, floor) {
				return fmt.Sprintf("replica %s runs %s", replica, release), true
			}
		case kind == store.DBLabelMalformed:
			return fmt.Sprintf("the database label %q names no release that can be read", c.Label), true
		case kind == store.DBLabelOther && c.SameRole && (c.LabelNull || c.Label == "" ||
			strings.Contains(strings.ToLower(c.Label), "wardyn")):
			label := strconv.Quote(c.Label)
			if c.LabelNull {
				label = "that cannot be read"
			}
			return fmt.Sprintf("a database session as this server's login, labelled %s, names no release", label), true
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
