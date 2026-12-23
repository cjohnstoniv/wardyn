// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// assistantPeerStore is the assistant token store with a fixed list of database sessions, or a read error.
type assistantPeerStore struct {
	*assistantTokenStore
	sessions []store.DBClientSession
	err      error
	reads    int
}

func (s *assistantPeerStore) DBClientSessions(context.Context) ([]store.DBClientSession, error) {
	s.reads++
	return s.sessions, s.err
}

func peerSession(label string) store.DBClientSession {
	return store.DBClientSession{Label: label, SameRole: true}
}

// TestAssistantTokenMint_PeerReleases pins the mint's replica check, with and without WARDYN_HA alike: an assistant
// token is refused while a database session is a server before 0.11.0-rc.7 under any login, carries a server label
// that cannot be read, or is a session of the server's own login with no label, and when the sessions
// cannot be read; an all-new set mints. The refusal's body names nothing; the log line names the session.
func TestAssistantTokenMint_PeerReleases(t *testing.T) {
	self := peerSession("wardynd/0.11.0-rc.8/wardyn-0-aaaa1111")
	cases := []struct {
		name       string
		sessions   []store.DBClientSession
		err        error
		wantStatus int
		wantReason string
		wantDetail string // a part of assistantStalePeer's log detail
	}{
		{name: "single replica", sessions: []store.DBClientSession{self}, wantStatus: http.StatusCreated},
		{name: "all new", sessions: []store.DBClientSession{
			self, peerSession("wardynd/0.11.0-rc.7/wardyn-1-cccc3333"), peerSession("wardynd/0.11.0/wardyn-2-dddd4444"), peerSession("wardynd/0.12.0-rc.1/wardyn-3-eeee5555"),
			{Label: "wardynd/0.11.0-rc.8/wardyn-4-abcd0000", SameRole: false}, // a new server under another login
			peerSession("wardynd-migrate/0.10.6"),                             // a subcommand serves no request
			{Label: "wardynd-migrate/0.10.6", SameRole: false},                // nor under another login
			{Label: "psql", SameRole: false},                                  // another login's client
			{Label: "", SameRole: false},                                      // another login's unlabelled client
			{LabelNull: true, SameRole: false},                                // another login's client whose label is masked
			peerSession("psql"),                                               // the server's own login, naming itself as no wardynd does
			peerSession("pg_dump"),                                            // a backup under the server's own login
		}, wantStatus: http.StatusCreated},
		{name: "stale peer", sessions: []store.DBClientSession{self, peerSession("wardynd/0.11.0-rc.6/wardyn-1-ffff6666")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "replica wardyn-1-ffff6666 runs 0.11.0-rc.6"},
		{name: "stale peer under another login", sessions: []store.DBClientSession{self, {Label: "wardynd/0.11.0-rc.6/wardyn-1-eeee7777", SameRole: false}},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "replica wardyn-1-eeee7777 runs 0.11.0-rc.6"},
		{name: "0.10 peer", sessions: []store.DBClientSession{peerSession("wardynd/0.10.6/wardyn-1-abab0000"), self},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "runs 0.10.6"},
		{name: "malformed server label", sessions: []store.DBClientSession{self, peerSession("wardynd/dev/wardyn-1")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "names no release that can be read"},
		{name: "malformed server label under another login", sessions: []store.DBClientSession{self, {Label: "wardynd/dev/wardyn-1", SameRole: false}},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "names no release that can be read"},
		{name: "own login, no wardynd label", sessions: []store.DBClientSession{self, peerSession("")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: `labelled ""`},
		{name: "own login, label unreadable", sessions: []store.DBClientSession{self, {LabelNull: true, SameRole: true}},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: "labelled that cannot be read"},
		{name: "own login, an old server named by its DSN", sessions: []store.DBClientSession{self, peerSession("wardynd")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantDetail: `labelled "wardynd"`},
		{name: "own login, Wardyn in another case", sessions: []store.DBClientSession{self, peerSession("My-Wardyn")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld},
		{name: "sessions unreadable", err: errors.New("permission denied"),
			wantStatus: http.StatusServiceUnavailable, wantReason: reasonAssistantTokenPeersUnreadable},
	}
	for _, tc := range cases {
		for _, ha := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ha=%v", tc.name, ha), func(t *testing.T) {
				detail, stale := assistantStalePeer(tc.sessions)
				if stale != (tc.wantReason == reasonAssistantTokenPeerTooOld) || !strings.Contains(detail, tc.wantDetail) {
					t.Errorf("assistantStalePeer = %q, %v; want stale %v saying %q", detail, stale, tc.wantReason == reasonAssistantTokenPeerTooOld, tc.wantDetail)
				}
				e := newAssistantTokenEnv(t)
				st := &assistantPeerStore{assistantTokenStore: e.st, sessions: tc.sessions, err: tc.err}
				e.srv.cfg.Store = st
				e.srv.cfg.HA = ha
				_, cookie := e.person()
				w := e.mintKind(cookie, "assistant")
				if st.reads != 1 {
					t.Errorf("sessions read %d times, want 1", st.reads)
				}
				if tc.wantReason == "" {
					if w.Code != tc.wantStatus {
						t.Fatalf("mint = %d %s, want %d", w.Code, w.Body, tc.wantStatus)
					}
				} else {
					body := wantReason(t, w, tc.wantStatus, tc.wantReason)
					if tc.wantReason == reasonAssistantTokenPeerTooOld && body.Error != assistantPeerTooOldMsg {
						t.Errorf("refusal = %q, want the generic %q", body.Error, assistantPeerTooOldMsg)
					}
					for _, c := range tc.sessions {
						if c.Label != "" && strings.Contains(w.Body.String(), c.Label) {
							t.Errorf("refusal body names the label %q: %s", c.Label, w.Body)
						}
					}
					if n := countAction(e.h.audit, "token.create"); n != 0 {
						t.Errorf("%d token.create rows after a refused mint, want 0", n)
					}
				}
				// An api token's mint never reads the sessions.
				before := st.reads
				if w := e.mintKind(cookie, "api"); w.Code != http.StatusCreated {
					t.Fatalf("api mint = %d %s, want 201", w.Code, w.Body)
				}
				if st.reads != before {
					t.Errorf("an api token's mint read the sessions")
				}
			})
		}
	}
}

// A store that cannot list the database sessions refuses the mint as unreadable, with or without WARDYN_HA.
func TestAssistantTokenMint_PeerReaderMissing(t *testing.T) {
	for _, ha := range []bool{false, true} {
		e := newAssistantTokenEnv(t)
		e.srv.cfg.Store = e.st // no DBClientSessions
		e.srv.cfg.HA = ha
		_, cookie := e.person()
		wantReason(t, e.mintKind(cookie, "assistant"), http.StatusServiceUnavailable, reasonAssistantTokenPeersUnreadable)
	}
}

// TestReleaseAtLeastScopeFloor pins the order against the assistant scope's floor, 0.11.0-rc.7: an rc.N
// prerelease sorts by N, as a number, and before its release; any other shape is not at least the floor. A label's
// release always meets the SemVer grammar (serverLabelRE), so a shape outside it never reaches this from one.
func TestReleaseAtLeastScopeFloor(t *testing.T) {
	atLeast := map[string]bool{
		"0.11.0-rc.7": true, "0.11.0-rc.8": true, "0.11.0-rc.10": true, "0.11.0-rc.99": true,
		"0.11.0": true, "0.11.1": true, "0.12.0-rc.1": true, "0.12.0": true, "1.0.0": true,
		"0.11.0-rc.6": false, "0.11.0-rc.1": false, "0.11.0-rc.0": false,
		"0.10.6": false, "0.10.2": false, "0.10.99": false, "0.9.10": false, "0.0.0": false,
		"0.11.0-beta.9": false, "0.11.0-rc": false, "0.11.0-rc.7.1": false, "0.11.0-rc.7+build.5": false,
		"": false, "dev": false, "0.11": false, "v0.11.0": false, "0.11.0.0": false, "-1.11.0": false,
	}
	for v, want := range atLeast {
		if got := releaseAtLeast(v, assistantScopeFloor); got != want {
			t.Errorf("releaseAtLeast(%q, %q) = %v, want %v", v, assistantScopeFloor, got, want)
		}
	}
	// Each strictly before the next.
	order := []string{"0.10.6", "0.11.0-rc.1", "0.11.0-rc.6", "0.11.0-rc.7", "0.11.0-rc.10", "0.11.0", "0.11.1-rc.1", "0.11.1", "1.0.0"}
	for i := range order {
		for j := range order {
			if got := releaseAtLeast(order[i], order[j]); got != (i >= j) {
				t.Errorf("releaseAtLeast(%q, %q) = %v, want %v", order[i], order[j], got, i >= j)
			}
		}
	}
}
