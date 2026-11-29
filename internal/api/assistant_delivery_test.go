// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantRelayPoll is the run's poll after seq after, decoded; the test fails on anything but a 200 turn.
func assistantRelayPoll(t *testing.T, srv *Server, run uuid.UUID, after int64) types.AssistantTurn {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleAssistantTurns(rec, assistantRunRequest(http.MethodGet, fmt.Sprintf("/api/v1/internal/assistant/turns?after=%d", after), "", run))
	var turn types.AssistantTurn
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &turn) != nil {
		t.Fatalf("turns after %d = %d %s", after, rec.Code, rec.Body)
	}
	return turn
}

// assistantHasHistory reports whether records carry the run-history section.
func assistantHasHistory(records []types.AssistantSection) bool {
	return slices.ContainsFunc(records, func(x types.AssistantSection) bool { return x.Label == assistant.LabelHistory })
}

// Run history turned off after the preview and before the first message delivers no host counts to the run: the
// message answers preview-stale and ends the session, and a first turn already stored is answered with the end
// turn, never its records. While history stays on, the same records are delivered.
func TestAssistantHistoryTurnedOffDeliversNoHostCounts(t *testing.T) {
	site, bind := assistantTwoProviders()
	site.Assistant.RunHistoryCounts = true
	f := newAssistantFake(site)
	f.templates = []types.RunTemplate{{ID: uuid.New(), Name: "deploy", Description: "ships the app"}}
	srv, _ := assistantSessionServer(t, f)
	person := "sub-history-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	records, _ := json.Marshal(map[string]any{"state": "records", "records": []types.AssistantSection{
		{Label: assistant.LabelTemplates, Text: "deploy: ships the app", Untrusted: true},
		{Label: assistant.LabelHistory, Text: "secret-host.example · allowed · 7", Untrusted: true},
	}})
	mk := func(firstTurn bool) (types.AssistantSession, uuid.UUID) {
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		evs := []types.AssistantEvent{{Seq: 1, Kind: types.AssistantEventState, Payload: records}}
		if firstTurn {
			evs = append(evs, types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
		}
		f.seed(s, evs...)
		return s, run
	}

	on, onRun := mk(true)
	if turn := assistantRelayPoll(t, srv, onRun, 0); turn.Kind != types.AssistantTurnUser || !assistantHasHistory(turn.Records) {
		t.Fatalf("with history on the first turn = %s with %d records, want the person's turn with the history", turn.Kind, len(turn.Records))
	}
	f.EndAssistantSession(t.Context(), on.ID, types.AssistantEndPerson)

	stored, storedRun := mk(true)
	unsent, unsentRun := mk(false)
	f.site.Assistant.RunHistoryCounts = false

	wantReason(t, doSSO(t, srv, http.MethodPost, assistantPath(unsent.ID, "/messages"), cookie, `{"text":"hello"}`), http.StatusConflict, reasonAssistantPreviewStale)
	if got := f.session(unsent.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
		t.Errorf("the message's session = %s/%s, want ended as turned_off", got.State, got.EndReason)
	}
	if slices.ContainsFunc(f.eventsOf(unsent.ID), func(e types.AssistantEvent) bool { return e.Kind == types.AssistantEventUserMessage }) {
		t.Error("the refused message was stored")
	}
	if turn := assistantRelayPoll(t, srv, unsentRun, 0); turn.Kind != types.AssistantTurnEnd || turn.Records != nil {
		t.Errorf("the refused message's poll = %s with %d records, want the end turn alone", turn.Kind, len(turn.Records))
	}

	turn := assistantRelayPoll(t, srv, storedRun, 0)
	if turn.Kind != types.AssistantTurnEnd || turn.SessionID != stored.ID || turn.Records != nil || turn.System != "" {
		t.Errorf("a stored first turn after history went off = %+v, want the end turn of %s alone", turn, stored.ID)
	}
	if raw, _ := json.Marshal(turn); strings.Contains(string(raw), "secret-host") {
		t.Errorf("the poll delivered the host counts: %s", raw)
	}
	if got := f.session(stored.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
		t.Errorf("the polled session = %s/%s, want ended as turned_off", got.State, got.EndReason)
	}
}

// A first turn whose target the person can no longer read is answered with the end turn and ends the session; one
// they still read is delivered with its records.
func TestAssistantDeliveryRechecksTheTarget(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	kept := types.RunTemplate{ID: uuid.New(), Name: "deploy", Description: "ships the app"}
	f.templates = []types.RunTemplate{kept}
	srv, _ := assistantSessionServer(t, f)
	person := "sub-target-" + uuid.NewString()
	records := json.RawMessage(`{"state":"records","records":[{"label":"templates","text":"deploy: ships the app","untrusted":true}]}`)
	mk := func(template uuid.UUID) (types.AssistantSession, uuid.UUID) {
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		s.TargetKey = template.String()
		f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: records},
			types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
		return s, run
	}
	readable, readableRun := mk(kept.ID)
	if turn := assistantRelayPoll(t, srv, readableRun, 0); turn.Kind != types.AssistantTurnUser || len(turn.Records) != 1 {
		t.Fatalf("a readable target's first turn = %s with %d records, want the person's turn with its records", turn.Kind, len(turn.Records))
	}
	f.EndAssistantSession(t.Context(), readable.ID, types.AssistantEndPerson)

	gone, goneRun := mk(uuid.New())
	if turn := assistantRelayPoll(t, srv, goneRun, 0); turn.Kind != types.AssistantTurnEnd || turn.Records != nil {
		t.Errorf("an unreadable target's first turn = %s with %d records, want the end turn alone", turn.Kind, len(turn.Records))
	}
	if got := f.session(gone.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
		t.Errorf("the session = %s/%s, want ended as turned_off", got.State, got.EndReason)
	}
}

// A new template draft whose records name a group-private template is never delivered once the person cannot see
// that template: neither when they leave the group nor when the template's visibility is withdrawn, while the role
// and the draft target stay valid. The message answers preview-stale and a stored first turn is answered with the
// end turn, carrying no template line; each ends the session. While the person still sees both templates, the
// records are delivered as stored.
func TestAssistantDeliveryRechecksTheTemplates(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	public := types.RunTemplate{ID: uuid.New(), Name: "deploy", Description: "ships the app"}
	private := types.RunTemplate{ID: uuid.New(), Name: "secret-ops", Description: "rotates the vault keys\nsecond line"}
	f.templates = []types.RunTemplate{public, private}
	f.templateGroups = map[uuid.UUID]string{private.ID: "ops"}
	srv, _ := assistantSessionServer(t, f)
	person := "sub-templates-" + uuid.NewString()
	f.groupsRec = &store.PrincipalGroups{Email: person + "@corp.example", Groups: []string{"ops"}}
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	records, _ := json.Marshal(map[string]any{"state": "records", "records": []types.AssistantSection{
		{Label: assistant.LabelTemplates, Text: "deploy: ships the app\nsecret-ops: rotates the vault keys", Untrusted: true},
	}})
	mk := func(firstTurn bool) (types.AssistantSession, uuid.UUID) {
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		s.Groups = []string{"ops"}
		evs := []types.AssistantEvent{{Seq: 1, Kind: types.AssistantEventState, Payload: records}}
		if firstTurn {
			evs = append(evs, types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
		}
		f.seed(s, evs...)
		return s, run
	}
	ok, okRun := mk(true)
	if turn := assistantRelayPoll(t, srv, okRun, 0); turn.Kind != types.AssistantTurnUser || len(turn.Records) != 1 ||
		!strings.Contains(turn.Records[0].Text, "secret-ops") {
		t.Fatalf("while both templates are visible the first turn = %s with %v, want the person's turn with its records", turn.Kind, turn.Records)
	}
	f.EndAssistantSession(t.Context(), ok.ID, types.AssistantEndPerson)

	for _, c := range []struct {
		name     string
		withdraw func()
	}{
		{"the person left the group", func() { f.groupsRec.Groups = []string{} }},
		{"the template's visibility was withdrawn", func() { f.groupsRec.Groups = []string{"ops"}; f.templateGroups[private.ID] = "sre" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.groupsRec.Groups, f.templateGroups[private.ID] = []string{"ops"}, "ops"
			stored, storedRun := mk(true)
			unsent, _ := mk(false)
			c.withdraw()

			wantReason(t, doSSO(t, srv, http.MethodPost, assistantPath(unsent.ID, "/messages"), cookie, `{"text":"hello"}`), http.StatusConflict, reasonAssistantPreviewStale)
			if got := f.session(unsent.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
				t.Errorf("the message's session = %s/%s, want ended as turned_off", got.State, got.EndReason)
			}
			turn := assistantRelayPoll(t, srv, storedRun, 0)
			if turn.Kind != types.AssistantTurnEnd || turn.Records != nil || turn.System != "" {
				t.Errorf("a stored first turn = %+v, want the end turn alone", turn)
			}
			raw, _ := json.Marshal(turn)
			for _, s := range []string{"secret-ops", "rotates the vault keys", "deploy", "ships the app"} {
				if strings.Contains(string(raw), s) {
					t.Errorf("the poll sent the template string %q: %s", s, raw)
				}
			}
			if got := f.session(stored.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
				t.Errorf("the polled session = %s/%s, want ended as turned_off", got.State, got.EndReason)
			}
		})
	}
}
