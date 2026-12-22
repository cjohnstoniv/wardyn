// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// runContextPeers is the PG store with a fixed list of database sessions: the rig's pool, and the shared database's
// other clients, hold sessions of the server's login with no release label, which the peer guard reads as too old.
type runContextPeers struct {
	PG       store.PG
	sessions []store.DBClientSession
}

func (p runContextPeers) DBClientSessions(context.Context) ([]store.DBClientSession, error) {
	return p.sessions, nil
}

// TestPG_RunContext_CreateChildPreset creates runs through the real door: a run keeps the trimmed client and
// environment and returns them on create and on read, a bad value is a 422 that creates nothing, a child
// has its parent's and cannot name its own, a preset launch keeps the launch's values, and a stored preset
// cannot carry them.
func TestPG_RunContext_CreateChildPreset(t *testing.T) {
	srv, pool := pgHarness(t)
	srv.cfg.AgentImages = composeAgentImages
	const rest = `"experience":"interactive","tools":[{"id":"claude-code","kind":"harness"}],"no_repositories_or_drives":true`

	// An older server connected: a create naming either is refused; one naming neither is not.
	srv.cfg.Store = overPG(runContextPeers{PG: store.NewPG(pool), sessions: []store.DBClientSession{peerSession("wardynd/0.11.3/wardyn-1-bbbb2222")}})
	for _, field := range []string{"client", "environment"} {
		old := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"title":"t","`+field+`":"acme",`+rest+`}`)
		if old.Code != http.StatusServiceUnavailable || reasonOf(t, old) != reasonRunContextPeerTooOld || old.Header().Get("Retry-After") != "60" {
			t.Errorf("a %s beside an older server = %d %s (Retry-After %q); want 503 %s and 60", field, old.Code, old.Body.String(),
				old.Header().Get("Retry-After"), reasonRunContextPeerTooOld)
		}
	}
	if plain := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"title":"t",`+rest+`}`); plain.Code != http.StatusCreated {
		t.Errorf("a run with neither beside an older server = %d %s, want 201", plain.Code, plain.Body.String())
	}
	srv.cfg.Store = overPG(runContextPeers{PG: store.NewPG(pool)})

	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"title":"t","client":"  acme ","environment":"prod-eu.1",`+rest+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var created types.AgentRun
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Client != "acme" || created.Environment != "prod-eu.1" {
		t.Errorf("create answered client %q environment %q, want acme and prod-eu.1", created.Client, created.Environment)
	}
	var read types.AgentRun
	if r := do(t, srv, http.MethodGet, "/api/v1/runs/"+created.ID.String(), adminToken, ""); r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &read) != nil || read.Client != "acme" || read.Environment != "prod-eu.1" {
		t.Errorf("read = %d %s; want client acme and environment prod-eu.1", r.Code, r.Body.String())
	}

	none := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"title":"t",`+rest+`}`)
	if none.Code != http.StatusCreated || strings.Contains(none.Body.String(), `"client"`) || strings.Contains(none.Body.String(), `"environment"`) {
		t.Errorf("a run with none = %d %s; want 201 and neither key", none.Code, none.Body.String())
	}
	for _, field := range []string{"client", "environment"} {
		bad := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"title":"t","`+field+`":"two words",`+rest+`}`)
		if bad.Code != http.StatusUnprocessableEntity || !strings.Contains(bad.Body.String(), `"reason":"run_context_invalid"`) || !strings.Contains(bad.Body.String(), runContextInvalidMsg) {
			t.Errorf("a bad %s = %d %s; want 422 run_context_invalid", field, bad.Code, bad.Body.String())
		}
	}

	// A child has its parent's values; a body naming either is refused.
	child := childRunRequest(client.CreateRunRequest{Task: "t"}, client.CreateRunRequest{Agent: "claude-code"}, read)
	if child.Client != "acme" || child.Environment != "prod-eu.1" {
		t.Errorf("child request client %q environment %q, want its parent's acme and prod-eu.1", child.Client, child.Environment)
	}
	for _, key := range []string{"client", "environment"} {
		_, refusal := childRunBody([]byte(`{"task":"t","` + key + `":"x"}`))
		wantChildRefusal(t, key, refusal, http.StatusBadRequest, reasonChildRunFieldRefused)
	}

	f := newPresetFixture(t)
	f.srv.cfg.Store = overPG(runContextPeers{PG: f.pg})
	if w := f.putPreset(t, "widgets", client.PresetRequest{Request: presetBundle()}); w.Code != http.StatusCreated {
		t.Fatalf("put preset = %d: %s", w.Code, w.Body.String())
	}
	launched := mustCreated(t, f.launch(t, client.CreateRunRequest{Preset: "widgets", Client: "acme", Environment: "prod"}))
	if launched.Client != "acme" || launched.Environment != "prod" {
		t.Errorf("preset launch kept client %q environment %q, want acme and prod", launched.Client, launched.Environment)
	}
	f.dispatched(t, launched.ID)
	for _, field := range []string{"client", "environment"} {
		bundle := presetBundle()
		if field == "client" {
			bundle.Client = "acme"
		} else {
			bundle.Environment = "prod"
		}
		w := f.putPreset(t, "baked-"+field, client.PresetRequest{Request: bundle})
		if w.Code != http.StatusBadRequest || reasonOf(t, w) != reasonPresetRequestInvalid || !strings.Contains(w.Body.String(), "request."+field+" is set per launch") {
			t.Errorf("a preset carrying %s = %d %s; want 400 %s (request.%s is set per launch)", field, w.Code, w.Body.String(), reasonPresetRequestInvalid, field)
		}
	}
}
