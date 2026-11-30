// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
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

// TestAssistantTokenMint_PeerReleases pins the mint's replica check: under WARDYN_HA an assistant token is refused
// while a database session is a replica before 0.11.0-rc.7 or names no release, and when the sessions cannot be
// read; an all-new replica set, and an install without WARDYN_HA, mint as before.
func TestAssistantTokenMint_PeerReleases(t *testing.T) {
	self := peerSession("wardynd/0.11.0-rc.8/wardyn-0-aaaa1111")
	cases := []struct {
		name       string
		ha         bool
		sessions   []store.DBClientSession
		err        error
		wantStatus int
		wantReason string
		wantText   string // a part of the refusal's sentence
	}{
		{name: "single replica", ha: true, sessions: []store.DBClientSession{self}, wantStatus: http.StatusCreated},
		{name: "no WARDYN_HA, never read", sessions: []store.DBClientSession{peerSession("wardynd/0.11.0-rc.6/old-bbbb2222")}, err: errors.New("unused"), wantStatus: http.StatusCreated},
		{name: "all new", ha: true, sessions: []store.DBClientSession{
			self, peerSession("wardynd/0.11.0-rc.7/wardyn-1-cccc3333"), peerSession("wardynd/0.11.0/wardyn-2-dddd4444"), peerSession("wardynd/0.12.0-rc.1/wardyn-3-eeee5555"),
			peerSession("wardynd-migrate/0.10.6"), // a subcommand serves no request
			{Label: "psql", SameRole: false},      // another role's client
			{LabelNull: true, SameRole: false},    // another role's client whose label is masked
		}, wantStatus: http.StatusCreated},
		{name: "stale peer", ha: true, sessions: []store.DBClientSession{self, peerSession("wardynd/0.11.0-rc.6/wardyn-1-ffff6666")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantText: "replica wardyn-1-ffff6666 runs 0.11.0-rc.6"},
		{name: "0.10 peer", ha: true, sessions: []store.DBClientSession{peerSession("wardynd/0.10.6/wardyn-1-abab0000"), self},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantText: "runs 0.10.6"},
		{name: "malformed server label", ha: true, sessions: []store.DBClientSession{self, peerSession("wardynd/dev/wardyn-1")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantText: "names no release that can be read"},
		{name: "own role, no wardynd label", ha: true, sessions: []store.DBClientSession{self, peerSession("")},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantText: `labelled ""`},
		{name: "own role, label unreadable", ha: true, sessions: []store.DBClientSession{self, {LabelNull: true, SameRole: true}},
			wantStatus: http.StatusConflict, wantReason: reasonAssistantTokenPeerTooOld, wantText: "labelled that cannot be read"},
		{name: "sessions unreadable", ha: true, err: errors.New("permission denied"),
			wantStatus: http.StatusServiceUnavailable, wantReason: reasonAssistantTokenPeersUnreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssistantTokenEnv(t)
			st := &assistantPeerStore{assistantTokenStore: e.st, sessions: tc.sessions, err: tc.err}
			e.srv.cfg.Store = st
			e.srv.cfg.HA = tc.ha
			_, cookie := e.person()
			w := e.mintKind(cookie, "assistant")
			if tc.wantReason == "" {
				if w.Code != tc.wantStatus {
					t.Fatalf("mint = %d %s, want %d", w.Code, w.Body, tc.wantStatus)
				}
			} else {
				body := wantReason(t, w, tc.wantStatus, tc.wantReason)
				if !strings.Contains(body.Error, tc.wantText) {
					t.Errorf("refusal %q does not say %q", body.Error, tc.wantText)
				}
				if n := countAction(e.h.audit, "token.create"); n != 0 {
					t.Errorf("%d token.create rows after a refused mint, want 0", n)
				}
			}
			if !tc.ha && st.reads != 0 {
				t.Errorf("sessions read %d times without WARDYN_HA, want 0", st.reads)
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

// Under WARDYN_HA a store that cannot list the database sessions refuses the mint as unreadable.
func TestAssistantTokenMint_PeerReaderMissing(t *testing.T) {
	e := newAssistantTokenEnv(t)
	e.srv.cfg.HA = true
	_, cookie := e.person()
	wantReason(t, e.mintKind(cookie, "assistant"), http.StatusServiceUnavailable, reasonAssistantTokenPeersUnreadable)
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
