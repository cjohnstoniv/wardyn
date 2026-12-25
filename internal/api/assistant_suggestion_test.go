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

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/store"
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

// A turn_end posted again, after its first post answered 500 or after a 202 the relay never saw, is the same turn:
// it answers 202 with the first end's seq, and the turn holds one end, one suggestion row and one suggestion event.
// A post that names its turn is matched by it even when the person's next turn was already waiting; one that names
// none ends the oldest open turn. The next turn gets its own end, row and event, and its retry is one too.
func TestAssistantTurnEndRetryCountsOnce(t *testing.T) {
	for _, named := range []bool{true, false} {
		for _, lost := range []string{"500", "202"} {
			t.Run(fmt.Sprintf("named %v after a %s", named, lost), func(t *testing.T) {
				site, bind := assistantTwoProviders()
				f := newAssistantFake(site)
				srv, _ := assistantSessionServer(t, f)
				tab := &assistantAuditTable{}
				srv.cfg.Audit = tab
				person := "sub-retry-" + uuid.NewString()
				run := f.seedRun(t, person)
				s := assistantLiveSession(person, &run, bind)
				f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
					types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)},
					types.AssistantEvent{Seq: 3, Kind: types.AssistantEventText, Payload: json.RawMessage(`{"text":"hello"}`)})
				next := func() int64 {
					e, err := f.AppendAssistantEvent(t.Context(), s.ID, types.AssistantEventUserMessage, []byte(`{"turn":"and then"}`))
					if err != nil {
						t.Fatal(err)
					}
					return e.Seq
				}
				payload := func(turn int64) string {
					if named {
						return fmt.Sprintf(`{"turn_seq":%d}`, turn)
					}
					return `{}`
				}
				var waiting int64
				if named {
					waiting = next()
				}
				evs := f.eventsOf(s.ID)
				want := evs[len(evs)-1].Seq + 1

				if lost == "500" {
					f.setAppendFail(true, types.AssistantEventSuggestion)
				}
				first := assistantTurnEndPost(srv, s, run, payload(2))
				f.setAppendFail(false, types.AssistantEventSuggestion)
				if code := map[string]int{"500": http.StatusInternalServerError, "202": http.StatusAccepted}[lost]; first.Code != code {
					t.Fatalf("the first post = %d %s, want %d", first.Code, first.Body, code)
				}
				retry := assistantTurnEndPost(srv, s, run, payload(2))
				var got struct {
					Seq int64 `json:"seq"`
				}
				if retry.Code != http.StatusAccepted || json.Unmarshal(retry.Body.Bytes(), &got) != nil || got.Seq != want {
					t.Fatalf("the retry = %d %s, want 202 with the first end's seq %d", retry.Code, retry.Body, want)
				}
				if n, _ := f.AssistantTurnCount(t.Context(), s.ID); n != 1 || tab.suggestions() != 1 ||
					!slices.Equal(assistantSuggestionEvents(f, s.ID), []int64{want}) {
					t.Fatalf("after the retry: %d ends, %d rows, events %v; want one of each, naming end %d", n, tab.suggestions(), assistantSuggestionEvents(f, s.ID), want)
				}

				if !named {
					waiting = next()
				}
				for i := range 2 {
					if rec := assistantTurnEndPost(srv, s, run, payload(waiting)); rec.Code != http.StatusAccepted {
						t.Fatalf("the next turn's end, post %d = %d %s, want 202", i+1, rec.Code, rec.Body)
					}
					if n, _ := f.AssistantTurnCount(t.Context(), s.ID); n != 2 || tab.suggestions() != 2 || len(assistantSuggestionEvents(f, s.ID)) != 2 {
						t.Fatalf("after the next turn's end, post %d: %d ends, %d rows, events %v; want two of each", i+1, n, tab.suggestions(), assistantSuggestionEvents(f, s.ID))
					}
				}
			})
		}
	}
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

// With two of the person's messages stored before the first is answered, the first answer's suggestion row hashes
// the first message with the records, never the one waiting behind it, whether its turn_end names the turn or
// leaves the store to place it.
func TestAssistantSuggestionHashesTheTurnItEnds(t *testing.T) {
	records := []types.AssistantSection{{Label: assistant.LabelUnit, Text: "unit a"}}
	recJSON, _ := json.Marshal(map[string]any{"state": "records", "records": records})
	for _, payload := range []string{`{"turn_seq":2}`, `{}`} {
		t.Run(payload, func(t *testing.T) {
			site, bind := assistantTwoProviders()
			f := newAssistantFake(site)
			srv, _ := assistantSessionServer(t, f)
			tab := &assistantAuditTable{}
			srv.cfg.Audit = tab
			person := "sub-queued-" + uuid.NewString()
			run := f.seedRun(t, person)
			s := assistantLiveSession(person, &run, bind)
			f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: recJSON},
				types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"first question"}`)},
				types.AssistantEvent{Seq: 3, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"second question"}`)},
				types.AssistantEvent{Seq: 4, Kind: types.AssistantEventText, Payload: json.RawMessage(`{"text":"answer one"}`)})
			if rec := assistantTurnEndPost(srv, s, run, payload); rec.Code != http.StatusAccepted {
				t.Fatalf("turn_end = %d %s", rec.Code, rec.Body)
			}
			tab.mu.Lock()
			defer tab.mu.Unlock()
			if len(tab.rows) != 1 {
				t.Fatalf("%d rows, want the one suggestion row", len(tab.rows))
			}
			var data struct {
				PromptDigest string `json:"prompt_digest"`
			}
			if err := json.Unmarshal(tab.rows[0].Data, &data); err != nil {
				t.Fatal(err)
			}
			want := assistant.PromptDigest(assistant.RecordBytes(records) + "first question")
			if wrong := assistant.PromptDigest(assistant.RecordBytes(records) + "second question"); data.PromptDigest == wrong {
				t.Fatalf("the first answer's row hashes the second message")
			}
			if data.PromptDigest != want {
				t.Errorf("prompt digest = %s, want %s: the records and the first message", data.PromptDigest, want)
			}
		})
	}
}

// A turn_end whose payload is an explicit null is refused at the door while a turn is outstanding, and nothing is
// stored; an omitted payload is the empty object and ends the turn. The store's placement of an end whose payload
// is not an object keeps only the turn it ends.
func TestAssistantTurnEndNullPayload(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-null-" + uuid.NewString()
	run := f.seedRun(t, person)
	s := assistantLiveSession(person, &run, bind)
	f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
		types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
	rec := httptest.NewRecorder()
	srv.handleAssistantPostEvent(rec, assistantRunRequest(http.MethodPost, "/api/v1/internal/assistant/events",
		`{"session_id":"`+s.ID.String()+`","kind":"turn_end","payload":null}`, run))
	wantReason(t, rec, http.StatusBadRequest, reasonInvalidRequestBody)
	if n := len(f.eventsOf(s.ID)); n != 2 {
		t.Fatalf("the refused end left %d events, want the 2 seeded", n)
	}
	rec = httptest.NewRecorder()
	srv.handleAssistantPostEvent(rec, assistantRunRequest(http.MethodPost, "/api/v1/internal/assistant/events",
		`{"session_id":"`+s.ID.String()+`","kind":"turn_end"}`, run))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("an omitted payload = %d %s, want 202", rec.Code, rec.Body)
	}
	for _, bad := range []string{"null", "[1]", "{", `"x"`} {
		stamped, repeat := store.AssistantTurnEndFor(f.eventsOf(s.ID)[:2], []byte(bad))
		if repeat != nil || string(stamped) != `{"turn_seq":2}` {
			t.Errorf("placing an end with payload %s = %s, %v; want only the turn it ends", bad, stamped, repeat)
		}
	}
	// Another spelling of turn_seq the reader would match (U+017F folds to s) does not outlive the stamp.
	stamped, _ := store.AssistantTurnEndFor(f.eventsOf(s.ID)[:2], []byte(`{"turn_\u017feq":9,"TURN_SEQ":9}`))
	if string(stamped) != `{"turn_seq":2}` {
		t.Errorf("placing an end that respells turn_seq = %s, want only the turn it ends", stamped)
	}
}

// assistantTurnEndSeq posts a turn_end with payload and returns the seq its 202 names.
func assistantTurnEndSeq(t *testing.T, srv *Server, s types.AssistantSession, run uuid.UUID, payload string) int64 {
	t.Helper()
	rec := assistantTurnEndPost(srv, s, run, payload)
	var got struct {
		Seq int64 `json:"seq"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("turn_end %s = %d %s, want 202", payload, rec.Code, rec.Body)
	}
	return got.Seq
}

// A relay that names no turn posts the end of the turn it was handed; posted again after the person's next message
// arrived, it is still that turn's end, placed by the record of the turn the poll handed over, and the next message
// is ended only once it has been handed over in turn. A tagged post of a turn whose end was stored untagged, as
// one from a relay that named none, is that end too.
func TestAssistantUnnumberedEndKeepsTheServedTurn(t *testing.T) {
	site, bind := assistantTwoProviders()
	newSession := func(t *testing.T, evs ...types.AssistantEvent) (*assistantFake, *Server, types.AssistantSession, uuid.UUID) {
		f := newAssistantFake(site)
		srv, _ := assistantSessionServer(t, f)
		srv.cfg.Audit = &assistantAuditTable{}
		person := "sub-served-" + uuid.NewString()
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		f.seed(s, append([]types.AssistantEvent{{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
			{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)}}, evs...)...)
		return f, srv, s, run
	}
	ends := func(f *assistantFake, s types.AssistantSession) int {
		n, _ := f.AssistantTurnCount(context.Background(), s.ID)
		return n
	}

	t.Run("a repeat after the next message", func(t *testing.T) {
		f, srv, s, run := newSession(t)
		if turn := assistantRelayPoll(t, srv, run, 0); turn.Seq != 2 {
			t.Fatalf("the first poll handed over turn %d, want 2", turn.Seq)
		}
		first := assistantTurnEndSeq(t, srv, s, run, `{}`)
		next, err := f.AppendAssistantEvent(t.Context(), s.ID, types.AssistantEventUserMessage, []byte(`{"turn":"and then"}`))
		if err != nil {
			t.Fatal(err)
		}
		if again := assistantTurnEndSeq(t, srv, s, run, `{}`); again != first || ends(f, s) != 1 {
			t.Fatalf("the repeat = end %d with %d ends, want end %d alone: the message waiting is not answered yet", again, ends(f, s), first)
		}
		if turn := assistantRelayPoll(t, srv, run, 2); turn.Seq != next.Seq {
			t.Fatalf("the next poll handed over turn %d, want %d", turn.Seq, next.Seq)
		}
		second := assistantTurnEndSeq(t, srv, s, run, `{}`)
		if second == first || ends(f, s) != 2 || assistantEndTurn(f.eventsOf(s.ID)[second-1]) != next.Seq {
			t.Fatalf("the next turn's end = %d with %d ends, want a new end of turn %d", second, ends(f, s), next.Seq)
		}
		if again := assistantTurnEndSeq(t, srv, s, run, `{}`); again != second || ends(f, s) != 2 {
			t.Errorf("the next turn's repeat = end %d with %d ends, want end %d and 2", again, ends(f, s), second)
		}
	})

	t.Run("a tagged repeat of an untagged end", func(t *testing.T) {
		f, srv, s, run := newSession(t,
			types.AssistantEvent{Seq: 3, Kind: types.AssistantEventTurnEnd, Payload: json.RawMessage(`{}`)},
			types.AssistantEvent{Seq: 4, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"and then"}`)})
		if again := assistantTurnEndSeq(t, srv, s, run, `{"turn_seq":2}`); again != 3 || ends(f, s) != 1 {
			t.Fatalf("a tagged repeat of the untagged end = end %d with %d ends, want end 3 alone", again, ends(f, s))
		}
		if next := assistantTurnEndSeq(t, srv, s, run, `{"turn_seq":4}`); next == 3 || ends(f, s) != 2 {
			t.Errorf("the next turn's end = %d with %d ends, want a new end", next, ends(f, s))
		}
	})
}

// assistantServedCount is how many served-turn records the session holds.
func assistantServedCount(f *assistantFake, id uuid.UUID) int {
	n := 0
	for _, e := range f.eventsOf(id) {
		if e.Kind == types.AssistantEventTurnServed {
			n++
		}
	}
	return n
}

// Polls that overlap, repeat or arrive out of order store one served record per turn handed over and none for a
// turn older than the newest on record, so the transcript stays bounded by its turns; an end that names no turn is
// still placed on the turn last handed over.
func TestAssistantServedRecordsStayOnePerTurn(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	srv.cfg.Audit = &assistantAuditTable{}
	person := "sub-polls-" + uuid.NewString()
	run := f.seedRun(t, person)
	s := assistantLiveSession(person, &run, bind)
	f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
		types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			srv.handleAssistantTurns(rec, assistantRunRequest(http.MethodGet, "/api/v1/internal/assistant/turns?after=0", "", run))
		}()
	}
	wg.Wait()
	if n := assistantServedCount(f, s.ID); n != 1 {
		t.Fatalf("8 overlapping polls of one turn stored %d served records, want 1", n)
	}
	for range 50 {
		assistantRelayPoll(t, srv, run, 0)
	}
	if n := assistantServedCount(f, s.ID); n != 1 {
		t.Fatalf("50 repeated polls stored %d served records, want 1", n)
	}

	assistantTurnEndSeq(t, srv, s, run, `{}`)
	next, err := f.AppendAssistantEvent(t.Context(), s.ID, types.AssistantEventUserMessage, []byte(`{"turn":"and then"}`))
	if err != nil {
		t.Fatal(err)
	}
	if turn := assistantRelayPoll(t, srv, run, 2); turn.Seq != next.Seq {
		t.Fatalf("the next poll handed over turn %d, want %d", turn.Seq, next.Seq)
	}
	before := len(f.eventsOf(s.ID))
	for range 20 {
		assistantRelayPoll(t, srv, run, 0) // an older poll, answered after the newer one
		assistantRelayPoll(t, srv, run, 2)
	}
	if n, grown := assistantServedCount(f, s.ID), len(f.eventsOf(s.ID))-before; n != 2 || grown != 0 {
		t.Fatalf("reordered polls left %d served records and %d new events, want 2 and none", n, grown)
	}
	end := assistantTurnEndSeq(t, srv, s, run, `{}`)
	if got := assistantEndTurn(f.eventsOf(s.ID)[end-1]); got != next.Seq {
		t.Errorf("an end naming no turn ended turn %d, want the last handed over, %d", got, next.Seq)
	}
}
