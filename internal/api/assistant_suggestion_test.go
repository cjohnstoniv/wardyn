// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantAuditTable keeps rows as the audit table keeps a replayed row: once per id and time. down refuses every
// row, as a recorder whose write and spool both failed does.
type assistantAuditTable struct {
	mu   sync.Mutex
	down bool
	rows []types.AuditEvent
}

func (a *assistantAuditTable) Record(_ context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return errors.New("audit store down")
	}
	if !slices.ContainsFunc(a.rows, func(x types.AuditEvent) bool { return x.ID == ev.ID && x.Time.Equal(ev.Time) }) {
		a.rows = append(a.rows, ev)
	}
	return nil
}

func (a *assistantAuditTable) setDown(down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down = down
}

// suggestions is how many assistant.suggestion.create rows the table holds.
func (a *assistantAuditTable) suggestions() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, ev := range a.rows {
		if ev.Action == assistantSuggestionAction {
			n++
		}
	}
	return n
}

// assistantSuggestionEvents is the turn_end seqs the session's suggestion events name.
func assistantSuggestionEvents(f *assistantFake, id uuid.UUID) []int64 {
	var out []int64
	for _, e := range f.eventsOf(id) {
		if e.Kind != types.AssistantEventSuggestion {
			continue
		}
		var p struct {
			TurnEnd int64 `json:"turn_end"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		out = append(out, p.TurnEnd)
	}
	return out
}

// A turn_end is never acknowledged before its suggestion row is durable: a turn read that fails, a suggestion event
// that cannot be written and an audit write that fails each answer 500, never 202. The next turn_end writes what the
// failed one still owes, and each turn ends with exactly one row and one suggestion event, however often it is
// retried.
func TestAssistantTurnEndWaitsForADurableSuggestionRow(t *testing.T) {
	for _, c := range []struct {
		name string
		arm  func(f *assistantFake, tab *assistantAuditTable, on bool)
		rows int // the rows the failed turn_end left
	}{
		{"the turn read fails", func(f *assistantFake, _ *assistantAuditTable, on bool) {
			f.setFindFail(on, types.AssistantEventText)
		}, 0},
		{"the suggestion event cannot be written", func(f *assistantFake, _ *assistantAuditTable, on bool) {
			f.setAppendFail(on, types.AssistantEventSuggestion)
		}, 1},
		{"the audit write fails", func(_ *assistantFake, tab *assistantAuditTable, on bool) { tab.setDown(on) }, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			site, bind := assistantTwoProviders()
			f := newAssistantFake(site)
			srv, _ := assistantSessionServer(t, f)
			tab := &assistantAuditTable{}
			srv.cfg.Audit = tab
			person := "sub-owed-" + uuid.NewString()
			run := f.seedRun(t, person)
			s := assistantLiveSession(person, &run, bind)
			f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
				types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)},
				types.AssistantEvent{Seq: 3, Kind: types.AssistantEventText, Payload: json.RawMessage(`{"text":"hello"}`)})
			post := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				srv.handleAssistantPostEvent(rec, assistantRunRequest(http.MethodPost, "/api/v1/internal/assistant/events",
					`{"session_id":"`+s.ID.String()+`","kind":"turn_end","payload":{}}`, run))
				return rec
			}

			c.arm(f, tab, true)
			if rec := post(); rec.Code == http.StatusAccepted {
				t.Fatalf("a turn_end whose suggestion row is owed = 202 %s", rec.Body)
			}
			if n := tab.suggestions(); n != c.rows {
				t.Fatalf("the failed turn_end left %d suggestion rows, want %d", n, c.rows)
			}
			if got := assistantSuggestionEvents(f, s.ID); len(got) != 0 {
				t.Fatalf("the failed turn_end stored suggestion events for %v", got)
			}
			c.arm(f, tab, false)

			if _, err := f.AppendAssistantEvent(context.Background(), s.ID, types.AssistantEventUserMessage, []byte(`{"turn":"more"}`)); err != nil {
				t.Fatal(err)
			}
			if rec := post(); rec.Code != http.StatusAccepted {
				t.Fatalf("the next turn_end = %d %s, want 202", rec.Code, rec.Body)
			}
			if err := srv.assistantSettleSuggestions(context.Background(), f, s); err != nil {
				t.Fatal(err)
			}
			if n := tab.suggestions(); n != 2 {
				t.Errorf("%d suggestion rows after the retry, want one per turn: 2", n)
			}
			if got := assistantSuggestionEvents(f, s.ID); len(got) != 2 || got[0] != 4 || got[0] == got[1] {
				t.Errorf("suggestion events name turn_ends %v, want the failed turn's 4 and the next one's", got)
			}
		})
	}
}

// The retention sweep writes an ended session's owed suggestion row before it removes the events the row is read
// from; while the row cannot be written the session keeps them, and once written there is one row.
func TestAssistantSweepWritesOwedSuggestionsFirst(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	tab := &assistantAuditTable{}
	srv.cfg.Audit = tab
	srv.cfg.RunOutputRetention = 72 * time.Hour
	person := "sub-owed-sweep-" + uuid.NewString()
	s := assistantLiveSession(person, nil, bind)
	ended := time.Now().Add(-100 * time.Hour)
	s.State, s.EndReason, s.EndedAt = types.AssistantSessionEnded, types.AssistantEndIdle, &ended
	f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
		types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)},
		types.AssistantEvent{Seq: 3, Kind: types.AssistantEventText, Payload: json.RawMessage(`{"text":"hello"}`)},
		types.AssistantEvent{Seq: 4, Kind: types.AssistantEventTurnEnd, Payload: json.RawMessage(`{}`), CreatedAt: ended.Add(-time.Minute)})

	tab.setDown(true)
	if err := srv.sweepAssistantSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(f.eventsOf(s.ID)); n != 4 || tab.suggestions() != 0 {
		t.Fatalf("with the row unwritable the sweep left %d events and %d rows, want 4 and 0", n, tab.suggestions())
	}
	tab.setDown(false)
	for range 2 {
		if err := srv.sweepAssistantSessions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.eventsOf(s.ID)); n != 0 || tab.suggestions() != 1 {
		t.Errorf("the sweep left %d events and %d suggestion rows, want 0 and 1", n, tab.suggestions())
	}
}

// setFindFail fails every event read that asks for kind while on is set.
func (f *assistantFake) setFindFail(on bool, kind string) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.findFail = ""
	if on {
		f.findFail = kind
	}
}

// setAppendFail fails every append of kind while on is set.
func (f *assistantFake) setAppendFail(on bool, kind string) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.appendFail = ""
	if on {
		f.appendFail = kind
	}
}

// assistantTurnEndPost posts a turn_end with payload for the session's run.
func assistantTurnEndPost(srv *Server, s types.AssistantSession, run uuid.UUID, payload string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.handleAssistantPostEvent(rec, assistantRunRequest(http.MethodPost, "/api/v1/internal/assistant/events",
		`{"session_id":"`+s.ID.String()+`","kind":"turn_end","payload":`+payload+`}`, run))
	return rec
}

// With no audit recorder configured the suggestion row has nowhere to go: the turn_end answers 500, never 202, and
// no suggestion event is stored, so the turn stays owed.
func TestAssistantTurnEndRefusedWithNoRecorder(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	srv.cfg.Audit = nil
	person := "sub-norecorder-" + uuid.NewString()
	run := f.seedRun(t, person)
	s := assistantLiveSession(person, &run, bind)
	f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
		types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
	if rec := assistantTurnEndPost(srv, s, run, `{}`); rec.Code == http.StatusAccepted {
		t.Fatalf("a turn_end with no recorder = 202 %s", rec.Body)
	}
	if got := assistantSuggestionEvents(f, s.ID); len(got) != 0 {
		t.Errorf("a turn_end with no recorder stored suggestion events for %v", got)
	}
	if owed, err := assistantOwedTurns(t.Context(), f, s.ID); err != nil || len(owed) != 1 {
		t.Errorf("owed turns = %v (%v), want the one turn_end", owed, err)
	}
}
