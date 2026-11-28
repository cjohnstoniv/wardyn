// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantEventMax is the largest payload the run may post: 256 KiB.
const assistantEventMax = 256 << 10

// mountAssistantInternalRoutes registers the run-token routes of the assistant. Neither is ever relayed: an
// assistant run is placed remote, never on a person's runner.
func (s *Server) mountAssistantInternalRoutes(r chi.Router) {
	r.Get("/internal/assistant/turns", s.handleAssistantTurns)
	r.Post("/internal/assistant/events", s.handleAssistantPostEvent)
	s.mountAssistantToolRoutes(r)
}

// assistantRunSession is the session the run's token speaks for: its live session, else its newest, else the same
// 404 an unknown run gets.
func (s *Server) assistantRunSession(w http.ResponseWriter, r *http.Request) (store.AssistantSessionStore, types.AssistantSession, bool) {
	ss, ok := s.assistantStore(w)
	if !ok {
		return nil, types.AssistantSession{}, false
	}
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return nil, types.AssistantSession{}, false
	}
	sess, err := ss.LiveAssistantSessionForRun(r.Context(), claims.RunID)
	if errors.Is(err, store.ErrNotFound) {
		sess, err = ss.LatestAssistantSessionForRun(r.Context(), claims.RunID)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reasonAssistantSessionNotFound, "Session not found.")
		return nil, types.AssistantSession{}, false
	}
	if err != nil {
		writeServerError(w, r, "read assistant session", err)
		return nil, types.AssistantSession{}, false
	}
	return ss, sess, true
}

// handleAssistantTurns is GET /internal/assistant/turns?after=N: the relay's long-poll, at most 25 seconds. It
// answers the next person turn or reset after N, each with its session id and, on the first turn and on a reset,
// the records and the system prompt; an end turn once the run has no live session. It waits for a wake of the
// run (assistantLive), never on a timer. A warm reuse that replaces the polled session on this run is followed
// to the new one, whose reset is numbered after every event the old session stored before the replace took its
// lock, so the relay reads the reset and carries on.
func (s *Server) handleAssistantTurns(w http.ResponseWriter, r *http.Request) {
	ss, sess, ok := s.assistantRunSession(w, r)
	if !ok {
		return
	}
	after, valid := assistantAfter(r)
	if !valid {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "after must be a number.")
		return
	}
	deadline := time.NewTimer(assistantLongPoll)
	defer deadline.Stop()
	for !s.assistantTurnsStep(w, r, ss, &sess, after, deadline.C) {
	}
}

// assistantTurnsStep is one read of the relay's long-poll, then its wait. It reports whether the poll has
// answered; a follow to the run's new session reads again at once.
func (s *Server) assistantTurnsStep(w http.ResponseWriter, r *http.Request, ss store.AssistantSessionStore, sess *types.AssistantSession, after int64, deadline <-chan time.Time) bool {
	run := uuid.Nil
	if sess.RunID != nil {
		run = *sess.RunID
	}
	wake, unwatch := s.assistantLive.watch(run)
	defer unwatch()
	cur, err := ss.GetAssistantSession(r.Context(), sess.ID, sess.Principal)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeServerError(w, r, "read assistant session", err)
		return true
	}
	// Not found is a session erasure renamed while this poll held it: it has ended.
	if err != nil || !cur.Live() {
		next, nerr := ss.LiveAssistantSessionForRun(r.Context(), run)
		if nerr == nil && next.ID != sess.ID {
			*sess = next
			return false
		}
		if nerr != nil && !errors.Is(nerr, store.ErrNotFound) {
			writeServerError(w, r, "read assistant session", nerr)
			return true
		}
		writeJSON(w, http.StatusOK, types.AssistantTurn{Kind: types.AssistantTurnEnd, SessionID: sess.ID})
		return true
	}
	ev, first, err := ss.NextAssistantTurn(r.Context(), sess.ID, after)
	if err == nil {
		turn, terr := s.assistantTurnOf(r, ss, *sess, ev, first)
		if terr != nil {
			writeServerError(w, r, "build assistant turn", terr)
			return true
		}
		// A turn that carries records is authorised again as it is delivered: a refusal with a reason ended the
		// session, so the run reads the end and never the records.
		if turn.System != "" {
			if ref := s.assistantDeliveryRefusal(r, ss, *sess, turn.Records); ref != nil {
				if ref.reason == "" {
					ref.write(w, r)
					return true
				}
				writeJSON(w, http.StatusOK, types.AssistantTurn{Kind: types.AssistantTurnEnd, SessionID: sess.ID})
				return true
			}
		}
		if err := assistantRecordServed(r.Context(), ss, sess.ID, ev.Seq); errors.Is(err, store.ErrAssistantSessionEnded) || errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, types.AssistantTurn{Kind: types.AssistantTurnEnd, SessionID: sess.ID})
			return true
		} else if err != nil {
			writeServerError(w, r, "record the served assistant turn", err)
			return true
		}
		writeJSON(w, http.StatusOK, turn)
		return true
	}
	if !errors.Is(err, store.ErrNotFound) {
		writeServerError(w, r, "read assistant turn", err)
		return true
	}
	select {
	case <-r.Context().Done():
		return true
	case <-deadline:
		w.WriteHeader(http.StatusNoContent)
		return true
	case <-wake:
		return false
	}
}

// assistantRecordServed stores that the turn at seq is handed to the run, unless the last turn handed over is that
// one already (a poll answered again after its reply was lost). It is stored before the run can read the turn, so
// a turn_end that names no turn is placed by it (store.AssistantTurnEndFor).
func assistantRecordServed(ctx context.Context, ss store.AssistantSessionStore, id uuid.UUID, seq int64) error {
	last, err := ss.FindAssistantEvents(ctx, id, store.AssistantEventFilter{Kinds: []string{types.AssistantEventTurnServed}, Limit: 1, Newest: true})
	if err != nil {
		return err
	}
	if len(last) == 1 && store.AssistantTurnSeq(last[0].Payload) == seq {
		return nil
	}
	body, _ := json.Marshal(map[string]int64{"turn_seq": seq})
	_, err = ss.AppendAssistantEvent(ctx, id, types.AssistantEventTurnServed, body)
	return err
}

// assistantTurnOf is the turn an event stands for. The first turn of a session and a reset carry the system
// prompt, the model, the tool names and the records: the ones stored when the session began, never rebuilt.
func (s *Server) assistantTurnOf(r *http.Request, ss store.AssistantSessionStore, sess types.AssistantSession, ev types.AssistantEvent, first bool) (types.AssistantTurn, error) {
	var p struct {
		Turn    string                   `json:"turn"`
		Text    string                   `json:"text"`
		Records []types.AssistantSection `json:"records"`
	}
	_ = json.Unmarshal(ev.Payload, &p)
	turn := types.AssistantTurn{Seq: ev.Seq, Kind: types.AssistantTurnUser, SessionID: sess.ID, Text: p.Turn}
	if ev.Kind == types.AssistantEventState {
		turn.Kind, turn.Text = types.AssistantTurnReset, ""
	}
	if !first && turn.Kind == types.AssistantTurnUser {
		return turn, nil
	}
	records := p.Records
	if records == nil {
		var err error
		if records, err = s.assistantStoredRecords(r.Context(), ss, sess.ID); err != nil {
			return turn, err
		}
	}
	turn.System, turn.Model, turn.Records, turn.Tools = assistant.SystemPrompt(sess.Purpose), sess.Binding.Model, records, assistantToolNames(sess.Purpose)
	return turn, nil
}

// assistantStoredRecords reads the records the session began with: the first of its state events that carries
// them, which the server wrote before the run could post anything (on a reuse, the reset that carries them; on a
// repository draft, the one the confirmation writes after its fetching state).
func (s *Server) assistantStoredRecords(ctx context.Context, ss store.AssistantSessionStore, id uuid.UUID) ([]types.AssistantSection, error) {
	evs, err := ss.FindAssistantEvents(ctx, id, store.AssistantEventFilter{Kinds: []string{types.AssistantEventState}, Limit: assistantRecordsScan})
	if err != nil {
		return nil, err
	}
	for _, ev := range evs {
		var p struct {
			State   string                   `json:"state"`
			Records []types.AssistantSection `json:"records"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.State == "records" {
			return p.Records, nil
		}
	}
	return nil, nil
}

// assistantRecordsScan is how many of a session's first state events are read for its records: its fetching
// state comes before them, and nothing else the server writes does.
const assistantRecordsScan = 4

// assistantRunEvent is the body of POST /internal/assistant/events. Everything but the kind and the session
// id is the payload, kept as the run sent it.
type assistantRunEvent struct {
	SessionID uuid.UUID       `json:"session_id"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// handleAssistantPostEvent is POST /internal/assistant/events: the run's own kinds only, each with the live
// session's id. A server-only kind is 400; an id that is not the live session's, such as a delayed call of a
// replaced session, is 409 and writes nothing; past store.AssistantSessionEventsMax events it is 429.
func (s *Server) handleAssistantPostEvent(w http.ResponseWriter, r *http.Request) {
	ss, sess, ok := s.assistantRunSession(w, r)
	if !ok {
		return
	}
	var ev assistantRunEvent
	body, ok := readCappedBody(w, r, assistantEventMax, "event")
	if !ok {
		return
	}
	if err := json.Unmarshal(body, &ev); err != nil || !types.AssistantRunEventKind(ev.Kind) || !assistantRunPayloadOK(ev) {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "the event is not one the run may post")
		return
	}
	if !sess.Live() || ev.SessionID != sess.ID {
		writeErrorReason(w, http.StatusConflict, reasonAssistantSessionNotFound, "That session is not the live one.")
		return
	}
	payload := ev.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	stored, err := ss.AppendAssistantRunEvent(r.Context(), sess.ID, ev.Kind, payload)
	if errors.Is(err, store.ErrAssistantSessionEnded) {
		writeErrorReason(w, http.StatusConflict, reasonAssistantSessionNotFound, "That session is not the live one.")
		return
	}
	if errors.Is(err, store.ErrAssistantSessionFull) {
		writeErrorReason(w, http.StatusTooManyRequests, reasonAssistantSessionEventsFull, "This session holds as many events as it may. Start a new session.")
		return
	}
	if err != nil {
		writeServerError(w, r, "append assistant event", err)
		return
	}
	s.assistantChanged(sess.ID, sess.RunID)
	if err := s.assistantAfterRunEvent(r, ss, sess, stored); err != nil {
		// The turn_end is stored and its suggestion row is still owed: the next turn_end and the retention sweep
		// write it, keyed by the turn. It is never acknowledged before the row is durable.
		writeServerError(w, r, "record assistant suggestion", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"seq": stored.Seq})
}

// assistantRunPayloadOK refuses a payload that is not a JSON object (an explicit null included; an omitted one is
// the empty object), a state payload that names a turn (the run cannot write a reset of its own), and any payload
// with records: only the server writes the records a session began with, and the audit row's prompt digest is
// taken from them.
func assistantRunPayloadOK(ev assistantRunEvent) bool {
	if len(ev.Payload) == 0 {
		return true
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(ev.Payload, &obj) != nil || obj == nil {
		return false
	}
	_, named := obj["turn"]
	_, records := obj["records"]
	return !records && !(ev.Kind == types.AssistantEventState && named)
}

// assistantAfterRunEvent does what a posted event owes: a ready state moves the session on; a turn_end writes the
// audit row and suggestion event of every turn that still owes them, its own included, and returns the failure of
// any; an idle or provider_error notice ends the session.
func (s *Server) assistantAfterRunEvent(r *http.Request, ss store.AssistantSessionStore, sess types.AssistantSession, ev types.AssistantEvent) error {
	ctx := r.Context()
	var p struct {
		State  string `json:"state"`
		Notice string `json:"notice"`
	}
	_ = json.Unmarshal(ev.Payload, &p)
	switch {
	case ev.Kind == types.AssistantEventState && p.State == "ready":
		_ = ss.TouchAssistantSession(ctx, sess.ID, true)
	case ev.Kind == types.AssistantEventTurnEnd:
		_ = ss.TouchAssistantSession(ctx, sess.ID, false)
		return s.assistantSettleSuggestions(ctx, ss, sess)
	case ev.Kind == types.AssistantEventNotice && p.Notice == "idle":
		s.endAssistantSession(ctx, ss, sess, types.AssistantEndIdle, true)
	case ev.Kind == types.AssistantEventNotice && p.Notice == "provider_error":
		s.endAssistantSession(ctx, ss, sess, types.AssistantEndProviderError, true)
	}
	return nil
}
