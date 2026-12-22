// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// runContextPeerStore answers a fixed list of database sessions, or a read error.
type runContextPeerStore struct {
	unsupportedRunStore
	sessions []store.DBClientSession
	err      error
}

func (s runContextPeerStore) DBClientSessions(context.Context) ([]store.DBClientSession, error) {
	return s.sessions, s.err
}

// TestRunContextPeerRefusal: a run carrying a client or an environment is refused, 503 with Retry-After for a
// server before 0.12.0-rc.1 and 503 when the sessions cannot be read; a run carrying neither is never refused. The
// body names no replica or release.
func TestRunContextPeerRefusal(t *testing.T) {
	self := peerSession("wardynd/0.12.0-rc.5/wardyn-0-aaaa1111")
	cases := []struct {
		name, client, environment string
		sessions                  []store.DBClientSession
		err                       error
		wantReason                string // "" when not refused
	}{
		{name: "current peers", client: "acme", environment: "prod",
			sessions: []store.DBClientSession{self, peerSession("wardynd/0.12.0-rc.1/wardyn-1-bbbb2222")}},
		{name: "a 0.11.3 peer, client", client: "acme", sessions: []store.DBClientSession{self, peerSession("wardynd/0.11.3/wardyn-1-bbbb2222")},
			wantReason: reasonRunContextPeerTooOld},
		{name: "a 0.11.2 peer, environment", environment: "prod", sessions: []store.DBClientSession{self, peerSession("wardynd/0.11.2/wardyn-1-bbbb2222")},
			wantReason: reasonRunContextPeerTooOld},
		{name: "sessions unreadable", client: "acme", environment: "prod", err: errors.New("permission denied"),
			wantReason: reasonRunContextPeersUnreadable},
		{name: "no labels, a stale peer", environment: "  ", sessions: []store.DBClientSession{self, peerSession("wardynd/0.11.3/wardyn-1-bbbb2222")}},
		{name: "no labels, sessions unreadable", err: errors.New("permission denied")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{cfg: Config{Store: runContextPeerStore{sessions: tc.sessions, err: tc.err}}}
			write, refused := srv.runContextPeerRefusal(context.Background(), tc.client, tc.environment)
			if refused != (tc.wantReason != "") {
				t.Fatalf("refused = %v, want %v", refused, tc.wantReason != "")
			}
			if !refused {
				return
			}
			w := httptest.NewRecorder()
			write(w)
			if w.Code != http.StatusServiceUnavailable || reasonOf(t, w) != tc.wantReason {
				t.Errorf("refusal = %d %s, want 503 %s", w.Code, w.Body.String(), tc.wantReason)
			}
			if got, want := w.Header().Get("Retry-After"), map[bool]string{true: "60"}[tc.wantReason == reasonRunContextPeerTooOld]; got != want {
				t.Errorf("Retry-After = %q, want %q", got, want)
			}
			if strings.Contains(w.Body.String(), "0.11") || strings.Contains(w.Body.String(), "wardyn-1") {
				t.Errorf("body %s names a replica or a release", w.Body.String())
			}
		})
	}
}

// A child run carries its parent's client and environment, so the child of a labelled parent is refused while an
// older server is connected, and the child of an unlabelled one is not.
func TestChildRunContextPeerRefusal(t *testing.T) {
	srv := &Server{cfg: Config{Store: runContextPeerStore{sessions: []store.DBClientSession{peerSession("wardynd/0.11.3/wardyn-1-bbbb2222")}}}}
	parent := childLiveParent()
	parent.Client, parent.Environment = "acme", "prod"
	req := childRunRequest(client.CreateRunRequest{Task: "t"}, client.CreateRunRequest{Agent: "claude-code"}, parent)
	if _, refused := srv.runContextPeerRefusal(context.Background(), req.Client, req.Environment); !refused {
		t.Error("the child of a labelled parent was not refused")
	}
	parent.Client, parent.Environment = "", ""
	req = childRunRequest(client.CreateRunRequest{Task: "t"}, client.CreateRunRequest{Agent: "claude-code"}, parent)
	if _, refused := srv.runContextPeerRefusal(context.Background(), req.Client, req.Environment); refused {
		t.Error("the child of an unlabelled parent was refused")
	}
}
