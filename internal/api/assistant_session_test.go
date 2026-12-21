// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantFake keeps sessions and events in memory, on the integration double that answers the availability
// reads. finds records every filtered read, so a test can pin the bounds; personReads counts the tool context's
// sign-in reads, the first read a target check makes. rowmu stands for the session row's lock the store appends
// and writes the draft under, taken before amu.
type assistantFake struct {
	*integStore
	store.TemplateStore
	rowmu       sync.Mutex
	amu         sync.Mutex
	sessions    map[uuid.UUID]types.AssistantSession
	events      map[uuid.UUID][]types.AssistantEvent
	finds       []store.AssistantEventFilter
	templates   []types.RunTemplate
	changes     map[uuid.UUID]types.GovernanceChange
	personReads int
	runIDsErr   error
	sweptBefore *time.Time
	swept       []uuid.UUID
	// runReadErr fails GetRun; afterRunRead runs after each run read GetRun answers, outside amu.
	runReadErr   error
	afterRunRead func()
	// endErr fails EndAssistantSession; endLost has it end the session yet answer false, as when another path
	// ended it first; sessReadErr fails GetAssistantSession and ReadAssistantEvents; liveForRunErr fails
	// LiveAssistantSessionForRun.
	endErr        error
	endLost       bool
	sessReadErr   error
	liveForRunErr error
	// findFail fails every event read that asks for that kind; appendFail fails every append of that kind.
	findFail   string
	appendFail string
	// groupsRec, when set, is the person's sign-in record; templateGroups holds a template back from anyone outside
	// the group it names.
	groupsRec      *store.PrincipalGroups
	templateGroups map[uuid.UUID]string
}

func newAssistantFake(site types.SiteConfig) *assistantFake {
	return &assistantFake{integStore: &integStore{govEscapeStore: newGovEscapeStore(&capStore{}), site: site},
		sessions: map[uuid.UUID]types.AssistantSession{}, events: map[uuid.UUID][]types.AssistantEvent{},
		changes: map[uuid.UUID]types.GovernanceChange{}}
}

// assistantSessionServer serves the fake with an SSO authenticator, as GET /me/assistant's tests do.
func assistantSessionServer(t *testing.T, f *assistantFake) (*Server, *harness) {
	t.Helper()
	h := newHarness(t)
	cfg := baseTestConfig(h, f)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Runner = &fakeRunner{}
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.MaskRegistry = secretmask.NewRegistry()
	return New(cfg), h
}

// assistantTwoProviders is a site where local-model providers a and b both serve compose on model m1, so
// either can be ready with no credential, and the binding on a.
func assistantTwoProviders() (types.SiteConfig, types.AssistantBinding) {
	a := assistantTestProvider("a", "uid-a", types.ModelProviderLocalModel, "m1")
	b := assistantTestProvider("b", "uid-b", types.ModelProviderLocalModel, "m1")
	site := assistantSiteConfig(&types.AssistantSettings{Compose: true,
		Providers: []types.AssistantProviderMark{assistantTestMark("a", true, false), assistantTestMark("b", true, false)}}, a, b)
	return site, types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"}
}

// assistantLiveSession is a live compose session of person on a new template draft. With no run it is
// fetching, so ending it stops nothing; a fetching session is a repository draft waiting for its files, so a
// test that writes to the session sets assistantStartedNoRun.
func assistantLiveSession(person string, run *uuid.UUID, b types.AssistantBinding) types.AssistantSession {
	state := types.AssistantSessionReady
	if run == nil {
		state = types.AssistantSessionFetching
	}
	return types.AssistantSession{ID: uuid.New(), RunID: run, Principal: person, Email: person + "@corp.example", Role: oidc.RoleUser,
		Purpose: types.AssistantCompose, TargetKind: types.AssistantTargetTemplate, Binding: b, State: state, CreatedAt: time.Now()}
}

// assistantStartedNoRun is s past its files, as a session that takes messages and edits is, still with no run so
// that ending it stops nothing.
func assistantStartedNoRun(s types.AssistantSession) types.AssistantSession {
	s.State = types.AssistantSessionStarting
	return s
}

func (f *assistantFake) seed(s types.AssistantSession, evs ...types.AssistantEvent) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.sessions[s.ID] = s
	for _, e := range evs {
		e.SessionID = s.ID
		f.events[s.ID] = append(f.events[s.ID], e)
	}
}

func (f *assistantFake) session(id uuid.UUID) types.AssistantSession {
	f.amu.Lock()
	defer f.amu.Unlock()
	return f.sessions[id]
}

func (f *assistantFake) eventsOf(id uuid.UUID) []types.AssistantEvent {
	f.amu.Lock()
	defer f.amu.Unlock()
	return slices.Clone(f.events[id])
}

// seedRun stores a running run of person.
func (f *assistantFake) seedRun(t *testing.T, person string) uuid.UUID {
	t.Helper()
	run, err := f.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: person, State: types.RunRunning, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (f *assistantFake) lastSeq(id uuid.UUID) int64 {
	evs := f.events[id]
	if len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

func (f *assistantFake) clashes(s types.AssistantSession) bool {
	for _, o := range f.sessions {
		if o.Live() && o.ID != s.ID && ((s.RunID != nil && o.RunID != nil && *o.RunID == *s.RunID) || (o.Principal == s.Principal && o.Purpose == s.Purpose)) {
			return true
		}
	}
	return false
}

func (f *assistantFake) CreateAssistantSession(_ context.Context, s types.AssistantSession) (types.AssistantSession, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.clashes(s) {
		return s, store.ErrAssistantSessionLive
	}
	s.CreatedAt = time.Now()
	f.sessions[s.ID] = s
	return s, nil
}

func (f *assistantFake) ReplaceAssistantSession(_ context.Context, old uuid.UUID, s types.AssistantSession, reset []byte) (types.AssistantSession, *uuid.UUID, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	o, ok := f.sessions[old]
	if !ok || !o.Live() {
		return s, nil, store.ErrNotFound
	}
	o.State, o.EndReason = types.AssistantSessionEnded, types.AssistantEndReplaced
	f.sessions[old] = o
	if f.clashes(s) {
		return s, nil, store.ErrAssistantSessionLive
	}
	s.CreatedAt = time.Now()
	f.sessions[s.ID] = s
	if reset != nil {
		f.events[s.ID] = append(f.events[s.ID], types.AssistantEvent{SessionID: s.ID, Seq: f.lastSeq(old) + 1, Kind: types.AssistantEventState, Payload: reset})
	}
	return s, o.RunID, nil
}

func (f *assistantFake) AttachAssistantRun(_ context.Context, session, run uuid.UUID) error {
	f.amu.Lock()
	defer f.amu.Unlock()
	s, ok := f.sessions[session]
	if !ok || s.State != types.AssistantSessionFetching {
		return store.ErrNotFound
	}
	s.RunID, s.State = &run, types.AssistantSessionStarting
	f.sessions[session] = s
	return nil
}

func (f *assistantFake) GetAssistantSession(_ context.Context, id uuid.UUID, principal string) (types.AssistantSession, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.sessReadErr != nil {
		return types.AssistantSession{}, f.sessReadErr
	}
	s, ok := f.sessions[id]
	if principal == "" || !ok || s.Principal != principal {
		return types.AssistantSession{}, store.ErrNotFound
	}
	return s, nil
}

func (f *assistantFake) findSession(match func(types.AssistantSession) bool) (types.AssistantSession, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	var out *types.AssistantSession
	for _, s := range f.sessions {
		if match(s) && (out == nil || s.CreatedAt.After(out.CreatedAt)) {
			out = &s
		}
	}
	if out == nil {
		return types.AssistantSession{}, store.ErrNotFound
	}
	return *out, nil
}

func (f *assistantFake) LiveAssistantSession(_ context.Context, principal string, purpose types.AssistantPurpose) (types.AssistantSession, error) {
	return f.findSession(func(s types.AssistantSession) bool {
		return s.Live() && s.Principal == principal && s.Purpose == purpose
	})
}

func (f *assistantFake) LiveAssistantSessionForRun(_ context.Context, run uuid.UUID) (types.AssistantSession, error) {
	f.amu.Lock()
	err := f.liveForRunErr
	f.amu.Unlock()
	if err != nil {
		return types.AssistantSession{}, err
	}
	return f.findSession(func(s types.AssistantSession) bool { return s.Live() && s.RunID != nil && *s.RunID == run })
}

func (f *assistantFake) LatestAssistantSessionForRun(_ context.Context, run uuid.UUID) (types.AssistantSession, error) {
	return f.findSession(func(s types.AssistantSession) bool { return s.RunID != nil && *s.RunID == run })
}

func (f *assistantFake) AssistantRunIDs(_ context.Context, runs []uuid.UUID) ([]uuid.UUID, error) {
	if f.runIDsErr != nil {
		return nil, f.runIDsErr
	}
	f.amu.Lock()
	defer f.amu.Unlock()
	out := []uuid.UUID{}
	for _, s := range f.sessions {
		if s.RunID != nil && slices.Contains(runs, *s.RunID) && !slices.Contains(out, *s.RunID) {
			out = append(out, *s.RunID)
		}
	}
	return out, nil
}

func (f *assistantFake) AssistantRunIDsCreated(context.Context, time.Time, time.Time) ([]uuid.UUID, error) {
	return nil, nil
}

func (f *assistantFake) AppendAssistantEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error) {
	return f.AppendAssistantEventBuilt(ctx, session, kind, func(store.AssistantEventFind) ([]byte, error) { return payload, nil })
}

// appendable is why session takes no event, nil when it does; amu is held.
func (f *assistantFake) appendable(session uuid.UUID) error {
	s, ok := f.sessions[session]
	if !ok {
		return store.ErrNotFound
	}
	if !s.Live() {
		return store.ErrAssistantSessionEnded
	}
	return nil
}

// AppendAssistantEventBuilt holds rowmu from the live check through build's reads to the append, as the store
// holds the row's lock.
func (f *assistantFake) AppendAssistantEventBuilt(ctx context.Context, session uuid.UUID, kind string, build func(store.AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error) {
	return f.appendBuilt(ctx, session, kind, 0, build)
}

// appendBuilt is AppendAssistantEventBuilt with the store's cap: with limit above zero it refuses once the
// session holds limit events, after a repeated turn end is recognised and under the same lock.
func (f *assistantFake) appendBuilt(ctx context.Context, session uuid.UUID, kind string, limit int, build func(store.AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error) {
	f.rowmu.Lock()
	defer f.rowmu.Unlock()
	f.amu.Lock()
	err := f.appendable(session)
	f.amu.Unlock()
	if err != nil {
		return types.AssistantEvent{}, err
	}
	payload, err := build(func(q store.AssistantEventFilter) ([]types.AssistantEvent, error) {
		return f.FindAssistantEvents(ctx, session, q)
	})
	if err != nil {
		return types.AssistantEvent{}, err
	}
	f.amu.Lock()
	defer f.amu.Unlock()
	if err := f.appendable(session); err != nil {
		return types.AssistantEvent{}, err
	}
	if kind == types.AssistantEventTurnEnd {
		var repeat *types.AssistantEvent
		if payload, repeat = store.AssistantTurnEndFor(f.events[session], payload); repeat != nil {
			return *repeat, nil
		}
	}
	if limit > 0 && len(f.events[session]) >= limit {
		return types.AssistantEvent{}, store.ErrAssistantSessionFull
	}
	if f.appendFail != "" && kind == f.appendFail {
		return types.AssistantEvent{}, errors.New("event write failed")
	}
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	e := types.AssistantEvent{SessionID: session, Seq: f.lastSeq(session) + 1, Kind: kind, Payload: payload, CreatedAt: time.Now()}
	f.events[session] = append(f.events[session], e)
	return e, nil
}

func (f *assistantFake) AppendAssistantRunEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error) {
	return f.appendBuilt(ctx, session, kind, store.AssistantSessionEventsMax, func(store.AssistantEventFind) ([]byte, error) { return payload, nil })
}

// ReadAssistantEvents reads the session's state, letters and page under one lock while principal owns it, as the
// store reads them from one snapshot.
func (f *assistantFake) ReadAssistantEvents(_ context.Context, session uuid.UUID, principal string, after int64, limit int) (store.AssistantEventsPage, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.sessReadErr != nil {
		return store.AssistantEventsPage{}, f.sessReadErr
	}
	s, ok := f.sessions[session]
	if principal == "" || !ok || s.Principal != principal {
		return store.AssistantEventsPage{}, store.ErrNotFound
	}
	var evs []types.AssistantEvent
	for _, e := range f.events[session] {
		if e.Seq > after && len(evs) < store.AssistantEventsLimit(limit) {
			evs = append(evs, e)
		}
	}
	return store.AssistantEventsPage{State: s.State, Letters: maps.Clone(s.PersonLetters), Events: evs}, nil
}

func (f *assistantFake) FindAssistantEvents(_ context.Context, session uuid.UUID, q store.AssistantEventFilter) ([]types.AssistantEvent, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.finds = append(f.finds, q)
	if f.findFail != "" && slices.Contains(q.Kinds, f.findFail) {
		return nil, errors.New("event read failed")
	}
	var picked []types.AssistantEvent
	for _, e := range f.events[session] {
		if e.Seq > q.After && (q.Before <= 0 || e.Seq < q.Before) && (len(q.Kinds) == 0 || slices.Contains(q.Kinds, e.Kind)) {
			picked = append(picked, e)
		}
	}
	n := store.AssistantEventsLimit(q.Limit)
	if len(picked) <= n {
		return picked, nil
	}
	if q.Newest {
		return slices.Clone(picked[len(picked)-n:]), nil
	}
	return slices.Clone(picked[:n]), nil
}

func assistantIsTurn(e types.AssistantEvent) bool {
	var p struct {
		Turn string `json:"turn"`
	}
	_ = json.Unmarshal(e.Payload, &p)
	return e.Kind == types.AssistantEventUserMessage || (e.Kind == types.AssistantEventState && p.Turn == "reset")
}

func (f *assistantFake) NextAssistantTurn(_ context.Context, session uuid.UUID, after int64) (types.AssistantEvent, bool, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if s, ok := f.sessions[session]; !ok || !s.Live() {
		return types.AssistantEvent{}, false, store.ErrNotFound
	}
	first := true
	for _, e := range f.events[session] {
		if !assistantIsTurn(e) {
			continue
		}
		if e.Seq > after {
			return e, first, nil
		}
		first = false
	}
	return types.AssistantEvent{}, false, store.ErrNotFound
}

func (f *assistantFake) RecordAssistantTurnServed(_ context.Context, session uuid.UUID, seq int64) (bool, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	s, ok := f.sessions[session]
	if !ok {
		return false, store.ErrNotFound
	}
	if !s.Live() {
		return false, store.ErrAssistantSessionEnded
	}
	for _, e := range f.events[session] {
		if e.Kind == types.AssistantEventTurnServed && store.AssistantTurnSeq(e.Payload) >= seq {
			return false, nil
		}
	}
	body, _ := json.Marshal(map[string]int64{"turn_seq": seq})
	f.events[session] = append(f.events[session], types.AssistantEvent{SessionID: session, Seq: f.lastSeq(session) + 1,
		Kind: types.AssistantEventTurnServed, Payload: body, CreatedAt: time.Now()})
	return true, nil
}

func (f *assistantFake) AssistantTurnCount(_ context.Context, session uuid.UUID) (int, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	n := 0
	for _, e := range f.events[session] {
		if e.Kind == types.AssistantEventTurnEnd {
			n++
		}
	}
	return n, nil
}

func (f *assistantFake) SetAssistantDraft(_ context.Context, session uuid.UUID, draft []byte) error {
	f.rowmu.Lock()
	defer f.rowmu.Unlock()
	f.amu.Lock()
	defer f.amu.Unlock()
	s, ok := f.sessions[session]
	if !ok || !s.Live() {
		return store.ErrNotFound
	}
	s.Draft = draft
	f.sessions[session] = s
	return nil
}

func (f *assistantFake) TouchAssistantSession(_ context.Context, session uuid.UUID, ready bool) error {
	f.amu.Lock()
	defer f.amu.Unlock()
	if s, ok := f.sessions[session]; ok && s.Live() && ready && s.State == types.AssistantSessionStarting {
		s.State = types.AssistantSessionReady
		f.sessions[session] = s
	}
	return nil
}

func (f *assistantFake) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	f.amu.Lock()
	err, after := f.runReadErr, f.afterRunRead
	f.amu.Unlock()
	if err != nil {
		return types.AgentRun{}, err
	}
	run, err := f.integStore.GetRun(ctx, id)
	if after != nil {
		after()
	}
	return run, err
}

// setRunRead sets the run read's error and its after-read step.
func (f *assistantFake) setRunRead(err error, after func()) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.runReadErr, f.afterRunRead = err, after
}

// runState is the stored state of run, read past the run read's error.
func (f *assistantFake) runState(t *testing.T, run uuid.UUID) types.RunState {
	t.Helper()
	r, err := f.integStore.GetRun(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	return r.State
}

func (f *assistantFake) EndAssistantSession(_ context.Context, session uuid.UUID, reason string) (bool, *uuid.UUID, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.endErr != nil {
		return false, nil, f.endErr
	}
	s, ok := f.sessions[session]
	if !ok || !s.Live() {
		return false, nil, nil
	}
	s.State, s.EndReason = types.AssistantSessionEnded, reason
	end := time.Now()
	if s.RunID != nil {
		if run, err := f.integStore.GetRun(context.Background(), *s.RunID); err == nil && run.State.IsTerminal() && run.EndedAt != nil && run.EndedAt.Before(end) {
			end = *run.EndedAt
		}
	}
	s.EndedAt = &end
	f.sessions[session] = s
	if f.endLost {
		return false, nil, nil
	}
	return true, s.RunID, nil
}

func (f *assistantFake) ExpireAssistantFetching(_ context.Context, session uuid.UUID, cutoff time.Time) (bool, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	s, ok := f.sessions[session]
	if !ok || s.State != types.AssistantSessionFetching || s.RunID != nil || s.CreatedAt.After(cutoff) {
		return false, nil
	}
	end := time.Now()
	s.State, s.EndReason, s.EndedAt, s.Draft = types.AssistantSessionEnded, types.AssistantEndIdle, &end, nil
	f.sessions[session] = s
	return true, nil
}

func (f *assistantFake) LiveAssistantSessionsOnEndedRuns(ctx context.Context, limit int) ([]types.AssistantSession, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	var out []types.AssistantSession
	for _, s := range f.sessions {
		if !s.Live() || s.RunID == nil {
			continue
		}
		if run, err := f.integStore.GetRun(ctx, *s.RunID); err == nil && !run.State.IsTerminal() {
			continue
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b types.AssistantSession) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out[:min(len(out), limit)], nil
}

func (f *assistantFake) EraseAssistantSessionPersonalFields(_ context.Context, principals []string) ([]store.ErasedAssistantSession, int, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	var ended []store.ErasedAssistantSession
	n := 0
	for id, s := range f.sessions {
		if !slices.Contains(principals, s.Principal) {
			continue
		}
		if s.Live() {
			s.State, s.EndReason = types.AssistantSessionEnded, types.AssistantEndErased
			ended = append(ended, store.ErasedAssistantSession{ID: id, RunID: s.RunID})
		}
		s.Principal, s.Email, s.Draft, s.PersonLetters, s.Groups = types.AssistantErasedPrincipal, "", nil, nil, []string{}
		f.sessions[id] = s
		n++
	}
	// As the store does, another person's letter for one of principals, matched without case, becomes the marker.
	for id, s := range f.sessions {
		letters := maps.Clone(s.PersonLetters)
		for label, name := range letters {
			if slices.ContainsFunc(principals, func(p string) bool { return strings.EqualFold(p, name) }) {
				letters[label] = types.AssistantErasedPrincipal
			}
		}
		s.PersonLetters = letters
		f.sessions[id] = s
	}
	return ended, n, nil
}

// sweepable is the store's predicate of a session the sweep cleans: ended before before, still holding something.
func (f *assistantFake) sweepable(s types.AssistantSession, before time.Time) bool {
	return !s.Live() && s.EndedAt != nil && s.EndedAt.Before(before) &&
		(len(f.events[s.ID]) > 0 || s.Draft != nil || s.PersonLetters != nil || len(s.Groups) > 0 || s.Email != "")
}

func (f *assistantFake) AssistantSessionsToSweep(_ context.Context, before time.Time, after store.AssistantSweepCursor, limit int) ([]types.AssistantSession, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.sweptBefore = &before
	var out []types.AssistantSession
	for _, s := range f.sessions {
		if f.sweepable(s, before) && after.After(*s.EndedAt, s.ID) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b types.AssistantSession) int {
		if c := a.EndedAt.Compare(*b.EndedAt); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	return out[:min(len(out), limit)], nil
}

func (f *assistantFake) SweepAssistantSessions(_ context.Context, before time.Time, ids []uuid.UUID) (int, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	n := 0
	for _, id := range ids {
		s, ok := f.sessions[id]
		if !ok || !f.sweepable(s, before) {
			continue
		}
		delete(f.events, id)
		s.Draft, s.PersonLetters, s.Groups, s.Email = nil, nil, []string{}, ""
		f.sessions[id] = s
		f.swept = append(f.swept, id)
		n++
	}
	return n, nil
}

func (f *assistantFake) GetPrincipalGroups(context.Context, string, string) (store.PrincipalGroups, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.personReads++
	if f.groupsRec != nil {
		return *f.groupsRec, nil
	}
	return store.PrincipalGroups{}, store.ErrNotFound
}

func (f *assistantFake) reads() int {
	f.amu.Lock()
	defer f.amu.Unlock()
	return f.personReads
}

func (f *assistantFake) ListUserTypes(context.Context) ([]types.UserType, error) { return nil, nil }

func (f *assistantFake) ListTemplatesVisible(_ context.Context, _ string, groups []string, _ store.Page) ([]types.RunTemplate, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	var out []types.RunTemplate
	for _, t := range f.templates {
		if g := f.templateGroups[t.ID]; g == "" || slices.Contains(groups, g) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *assistantFake) GetGovernanceChange(_ context.Context, id uuid.UUID) (types.GovernanceChange, error) {
	ch, ok := f.changes[id]
	if !ok {
		return ch, store.ErrNotFound
	}
	return ch, nil
}

// assistantPath is a session route.
func assistantPath(id uuid.UUID, tail string) string {
	return "/api/v1/assistant/sessions/" + id.String() + tail
}

// A session's own binding holds only while its provider, UID, mark, model, grant and credential all hold, whatever
// another provider answers. Availability stays ready in every case where the binding stopped holding, and never on the
// binding's own provider, UID and model; where only b is left a candidate (only), it is ready on b.
func TestAssistantBindingHolds(t *testing.T) {
	newState := func() (*types.AssistantSettings, []types.ModelProvider) {
		set := &types.AssistantSettings{Compose: true, Providers: []types.AssistantProviderMark{
			{ProviderID: "a", Compose: true, Models: []string{"m1", "m2"}}, {ProviderID: "b", Compose: true, Models: []string{"m1"}}}}
		return set, []types.ModelProvider{
			assistantTestProvider("a", "uid-a", types.ModelProviderAnthropicAPIKey, "m1"),
			assistantTestProvider("b", "uid-b", types.ModelProviderAnthropicAPIKey, "m1")}
	}
	bind := types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"}
	never := func(types.ModelProvider) bool { return false }
	all := func(types.ModelProvider) bool { return true }
	notA := func(p types.ModelProvider) bool { return p.ID != "a" }
	cases := []struct {
		name      string
		change    func(*types.AssistantSettings, []types.ModelProvider)
		deny      []string
		allowed   []string
		connected func(types.ModelProvider) bool
		want      string
		only      string // the one provider left a candidate, "" when the binding's provider may still serve a new session
	}{
		{"healthy", func(*types.AssistantSettings, []types.ModelProvider) {}, nil, nil, all, "", ""},
		{"purpose off", func(s *types.AssistantSettings, _ []types.ModelProvider) { s.Compose = false }, nil, nil, all, reasonAssistantOff, ""},
		{"mark removed", func(s *types.AssistantSettings, _ []types.ModelProvider) { s.Providers = s.Providers[1:] }, nil, nil, all, reasonAssistantSessionProviderChanged, "b"},
		{"mark stops serving the purpose", func(s *types.AssistantSettings, _ []types.ModelProvider) { s.Providers[0].Compose = false }, nil, nil, all, reasonAssistantSessionProviderChanged, "b"},
		{"unit denies the provider", func(*types.AssistantSettings, []types.ModelProvider) {}, []string{"uid-a"}, nil, all, reasonAssistantSessionProviderChanged, "b"},
		{"model leaves the mark", func(s *types.AssistantSettings, _ []types.ModelProvider) { s.Providers[0].Models = []string{"m2"} }, nil, nil, all, reasonAssistantSessionProviderChanged, ""},
		{"model leaves the person's allowed models", func(*types.AssistantSettings, []types.ModelProvider) {}, nil, []string{"m2"}, all, reasonAssistantSessionProviderChanged, ""},
		{"UID rotated", func(_ *types.AssistantSettings, ps []types.ModelProvider) { ps[0].UID = "uid-rotated" }, nil, nil, all, reasonAssistantSessionProviderChanged, ""},
		{"credential removed", func(*types.AssistantSettings, []types.ModelProvider) {}, nil, nil, notA, reasonAssistantSessionProviderChanged, "b"},
		{"provider disabled", func(_ *types.AssistantSettings, ps []types.ModelProvider) { ps[0].Disabled = true }, nil, nil, all, reasonAssistantSessionProviderChanged, "b"},
	}
	for _, c := range cases {
		set, ps := newState()
		c.change(set, ps)
		if got := assistantBindingHolds(set, types.AssistantCompose, bind, ps, never, c.deny, c.allowed, c.connected); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		if c.want != reasonAssistantSessionProviderChanged {
			continue
		}
		ans := assistantAvailability(set, types.AssistantCompose, ps, never, c.deny, c.allowed, c.connected)
		uid := ""
		if i := slices.IndexFunc(ps, func(p types.ModelProvider) bool { return p.ID == ans.ProviderID }); i >= 0 {
			uid = ps[i].UID
		}
		switch {
		case ans.State != types.AssistantReady:
			t.Errorf("%s: availability = %+v, want ready: the binding stopped holding, another candidate did not", c.name, ans)
		case ans.ProviderID == bind.ProviderID && uid == bind.ProviderUID && ans.Model == bind.Model:
			t.Errorf("%s: availability = %+v on %s, the binding's own provider, UID and model, which no longer hold", c.name, ans, uid)
		case c.only != "" && ans.ProviderID != c.only:
			t.Errorf("%s: availability = %+v, want ready on %s, the only provider left a candidate", c.name, ans, c.only)
		}
	}
}

// A live session's own binding is re-checked on every message and every edit: each change below answers 409 with
// its reason and ends the session as turned_off, while GET /me/assistant, when only the session's provider stopped
// holding, still answers ready, never on the binding's own provider, UID and model, and on b where only b is left.
func TestAssistantMessageAndEditStillAvailable(t *testing.T) {
	change := uuid.New()
	cases := []struct {
		name   string
		alter  func(*types.SiteConfig)
		review bool
		reason string
		ready  bool   // GET /me/assistant still answers ready, never on the binding
		only   string // the one provider left a candidate, "" when the binding's provider may still serve a new session
	}{
		{"purpose off", func(sc *types.SiteConfig) { sc.Assistant.Compose = false }, false, reasonAssistantOff, false, ""},
		{"mark removed from a", func(sc *types.SiteConfig) { sc.Assistant.Providers = sc.Assistant.Providers[1:] }, false, reasonAssistantSessionProviderChanged, true, "b"},
		{"model leaves a's mark", func(sc *types.SiteConfig) { sc.Assistant.Providers[0].Models = []string{"m2"} }, false, reasonAssistantSessionProviderChanged, true, ""},
		{"a's UID rotated", func(sc *types.SiteConfig) { sc.ModelProviders.Providers[0].UID = "uid-rotated" }, false, reasonAssistantSessionProviderChanged, true, ""},
		{"the change's kind becomes never sent", func(sc *types.SiteConfig) { sc.Assistant.NeverSentKinds = []string{govKindUnit} }, true, reasonAssistantKindNeverSent, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			site, bind := assistantTwoProviders()
			if c.review {
				site.Assistant.Review = true
				site.Assistant.Providers[0].Review, site.Assistant.Providers[1].Review = true, true
			}
			f := newAssistantFake(site)
			srv, _ := assistantSessionServer(t, f)
			person := "sub-avail-" + uuid.NewString()
			// The person proposed the change, so they can still read the target a message rechecks.
			f.changes[change] = types.GovernanceChange{ID: change, TargetKind: govKindUnit, ProposedBy: person}
			cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
			mk := func() types.AssistantSession {
				s := assistantStartedNoRun(assistantLiveSession(person+"-"+uuid.NewString(), nil, bind))
				s.Principal = person
				if c.review {
					s.Purpose, s.TargetKind, s.TargetKey = types.AssistantReview, types.AssistantTargetChange, change.String()
				}
				return s
			}
			healthy := mk()
			f.seed(healthy)
			if w := doSSO(t, srv, http.MethodPost, assistantPath(healthy.ID, "/messages"), cookie, `{"text":"hello"}`); w.Code != http.StatusAccepted {
				t.Fatalf("a message while everything holds = %d %s, want 202", w.Code, w.Body)
			}
			f.EndAssistantSession(context.Background(), healthy.ID, types.AssistantEndPerson)
			c.alter(&f.site)
			for _, route := range []struct{ path, body string }{{"/messages", `{"text":"hello"}`}, {"/edits", `{"draft":{},"changed":[]}`}} {
				s := mk()
				f.seed(s)
				wantReason(t, doSSO(t, srv, http.MethodPost, assistantPath(s.ID, route.path), cookie, route.body), http.StatusConflict, c.reason)
				if got := f.session(s.ID); got.Live() || got.EndReason != types.AssistantEndTurnedOff {
					t.Errorf("%s: session = %s/%s, want ended as turned_off", route.path, got.State, got.EndReason)
				}
			}
			if c.ready {
				w := doSSO(t, srv, http.MethodGet, "/api/v1/me/assistant?purpose=compose", cookie, "")
				var ans availabilityAnswer
				if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || ans.State != types.AssistantReady {
					t.Fatalf("GET /me/assistant = %d %s, want ready: the binding stopped holding, another candidate did not", w.Code, w.Body)
				}
				p, _ := modelProviderByID(f.site.ModelProviders, ans.ProviderID)
				if ans.ProviderID == bind.ProviderID && p.UID == bind.ProviderUID && ans.Model == bind.Model {
					t.Errorf("GET /me/assistant = %s on %s, the binding's own provider, UID and model, which no longer hold", w.Body, p.UID)
				}
				if c.only != "" && ans.ProviderID != c.only {
					t.Errorf("GET /me/assistant = %s, want ready on %s, the only provider left a candidate", w.Body, c.only)
				}
			}
		})
	}
}

// An edit is capped in fields, field names, values and draft size, and spends from the bucket messages spend.
func TestAssistantEditsAreCappedAndShareTheMessageBucket(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-edits-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	s := assistantStartedNoRun(assistantLiveSession(person, nil, bind))
	f.seed(s)
	path := assistantPath(s.ID, "/edits")
	edit := func(n, value int, draft string) string {
		changed := make([]assistantEditField, n)
		for i := range changed {
			changed[i] = assistantEditField{Field: fmt.Sprintf("f%d", i), Value: strings.Repeat("v", value)}
		}
		b, _ := json.Marshal(map[string]any{"draft": json.RawMessage(draft), "changed": changed})
		return string(b)
	}
	for name, body := range map[string]string{
		"51 fields":             edit(assistantEditFieldsMax+1, 1, `{}`),
		"a value of 8001":       edit(1, assistantEditValueMax+1, `{}`),
		"a draft over 256 KiB":  edit(1, 1, `{"d":"`+strings.Repeat("x", assistantDraftMax)+`"}`),
		"a field name over 200": `{"draft":{},"changed":[{"field":"` + strings.Repeat("f", assistantEditFieldMax+1) + `","value":"v"}]}`,
	} {
		wantReason(t, doSSO(t, srv, http.MethodPost, path, cookie, body), http.StatusBadRequest, reasonInvalidRequestBody)
		if n := len(f.eventsOf(s.ID)); n != 0 {
			t.Fatalf("%s: %d events stored", name, n)
		}
	}
	accepted := 0
	for range 30 {
		w := doSSO(t, srv, http.MethodPost, path, cookie, edit(assistantEditFieldsMax, 10, `{}`))
		if w.Code == http.StatusTooManyRequests {
			break
		}
		if w.Code != http.StatusAccepted {
			t.Fatalf("edit = %d %s", w.Code, w.Body)
		}
		accepted++
	}
	if accepted == 0 || accepted >= 30 {
		t.Fatalf("accepted %d edits in a row, want the bucket to refuse within its burst", accepted)
	}
	wantReason(t, doSSO(t, srv, http.MethodPost, assistantPath(s.ID, "/messages"), cookie, `{"text":"hi"}`), http.StatusTooManyRequests, reasonAssistantRateLimited)
}

// assistantEditField is one changed field as the edits route takes it.
type assistantEditField struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

// A turn reads only the person's edits since their last message, and only the latest window of them, however long
// the transcript: past 5000 events the edits after the last message are read and older ones are not re-sent. No
// read asks for more than the read cap, and none reads the transcript from seq 0 as a whole.
func TestAssistantPendingEditsReadABoundedWindow(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	s := assistantLiveSession("sub-window-"+uuid.NewString(), nil, bind)
	var evs []types.AssistantEvent
	edit := func(field, value string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"changed": []assistantEditField{{field, value}}})
		return b
	}
	for i := 1; i <= 6000; i++ {
		e := types.AssistantEvent{Seq: int64(i), Kind: types.AssistantEventText, Payload: json.RawMessage(`{"text":"x"}`)}
		switch {
		case i == 10 || i == 5990:
			e.Kind, e.Payload = types.AssistantEventUserMessage, json.RawMessage(`{"turn":"t"}`)
		case i == 20:
			e.Kind, e.Payload = types.AssistantEventPersonEdit, edit("old", "stale")
		case i == 5995:
			e.Kind, e.Payload = types.AssistantEventPersonEdit, edit("name", "first")
		case i == 5998:
			e.Kind, e.Payload = types.AssistantEventPersonEdit, edit("name", "second")
		case i == 5999:
			e.Kind, e.Payload = types.AssistantEventPersonEdit, edit("hosts", "a.example")
		}
		evs = append(evs, e)
	}
	f.seed(s, evs...)
	got, err := assistantPendingEdits(func(q store.AssistantEventFilter) ([]types.AssistantEvent, error) {
		return f.FindAssistantEvents(context.Background(), s.ID, q)
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []assistantEditField{{"name", "second"}, {"hosts", "a.example"}}; len(got) != 2 || got[0].Field != want[0].Field ||
		got[0].Value != want[0].Value || got[1].Field != want[1].Field || got[1].Value != want[1].Value {
		t.Errorf("pending edits = %+v, want %+v", got, want)
	}
	assistantFindsBounded(t, f)
}

// heldSendStore holds the first message after it read the pending edits, still under the row's lock, until
// release is closed; editing is closed when the edit is about to write the draft.
type heldSendStore struct {
	*assistantFake
	read, release, editing chan struct{}
	once                   sync.Once
}

func (s *heldSendStore) AppendAssistantEventBuilt(ctx context.Context, session uuid.UUID, kind string, build func(store.AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error) {
	return s.assistantFake.AppendAssistantEventBuilt(ctx, session, kind, func(find store.AssistantEventFind) ([]byte, error) {
		payload, err := build(find)
		s.once.Do(func() {
			close(s.read)
			<-s.release
		})
		return payload, err
	})
}

func (s *heldSendStore) SetAssistantDraft(ctx context.Context, session uuid.UUID, draft []byte) error {
	close(s.editing)
	return s.assistantFake.SetAssistantDraft(ctx, session, draft)
}

// assistantWithin fails the test when ch yields nothing within 30 seconds, so a missing hold fails instead of
// hanging the run.
func assistantWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("no %s within 30s", what)
		var zero T
		return zero
	}
}

// Two clients: one message is held after it read the pending edits and before it is stored, and an edit sent then
// waits on the session's lock. Once the message is released the edit lands after it, so the edit goes with
// exactly one turn, the next one, and never with neither. The edit is not awaited before the release: under the
// lock it cannot finish until the message does.
func TestAssistantEditDuringASendGoesWithExactlyOneTurn(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	st := &heldSendStore{assistantFake: f, read: make(chan struct{}), release: make(chan struct{}), editing: make(chan struct{})}
	srv.cfg.Store = st
	person := "sub-held-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	s := assistantStartedNoRun(assistantLiveSession(person, nil, bind))
	f.seed(s)
	sent, edited := make(chan int, 1), make(chan int, 1)
	go func() {
		sent <- doSSO(t, srv, http.MethodPost, assistantPath(s.ID, "/messages"), cookie, `{"text":"first"}`).Code
	}()
	assistantWithin(t, st.read, "message read of the pending edits")
	go func() {
		edited <- doSSO(t, srv, http.MethodPost, assistantPath(s.ID, "/edits"), cookie, `{"draft":{},"changed":[{"field":"name","value":"mine"}]}`).Code
	}()
	assistantWithin(t, st.editing, "edit attempt")
	close(st.release)
	if c := assistantWithin(t, sent, "first message answer"); c != http.StatusAccepted {
		t.Fatalf("first message = %d, want 202", c)
	}
	if c := assistantWithin(t, edited, "edit answer"); c != http.StatusAccepted {
		t.Fatalf("edit = %d, want 202", c)
	}
	if w := doSSO(t, srv, http.MethodPost, assistantPath(s.ID, "/messages"), cookie, `{"text":"second"}`); w.Code != http.StatusAccepted {
		t.Fatalf("second message = %d %s, want 202", w.Code, w.Body)
	}
	var turns []string
	for _, e := range f.eventsOf(s.ID) {
		if e.Kind != types.AssistantEventUserMessage {
			continue
		}
		var p struct {
			Turn string `json:"turn"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		turns = append(turns, p.Turn)
	}
	carried := 0
	for _, turn := range turns {
		if strings.Contains(turn, "changed name to mine") {
			carried++
		}
	}
	if len(turns) != 2 || carried != 1 || !strings.Contains(turns[1], "changed name to mine") {
		t.Fatalf("turns = %q, want the edit in exactly one turn, the second", turns)
	}
}

// assistantFindsBounded fails when a read asked for more than the read cap, or read from seq 0 more than the one
// record a first turn needs.
func assistantFindsBounded(t *testing.T, f *assistantFake) {
	t.Helper()
	f.amu.Lock()
	defer f.amu.Unlock()
	if len(f.finds) == 0 {
		t.Fatal("no bounded read was made")
	}
	for _, q := range f.finds {
		if q.Limit > store.AssistantEventsReadMax || q.Limit <= 0 {
			t.Errorf("a read asked for %d events, outside 1..%d", q.Limit, store.AssistantEventsReadMax)
		}
		if q.After == 0 && q.Before == 0 && len(q.Kinds) == 0 {
			t.Errorf("a read took the transcript from seq 0 with no kind or bound: %+v", q)
		}
	}
}

// Warm reuse: a relay poll open on the run when the person starts again on the same binding is answered with the
// new session's reset, never end, so the run carries on; the old session ends as replaced and the run is kept. The
// reset carries the records the preview showed, byte for byte.
func TestAssistantWarmReuseAnswersTheOpenPollWithReset(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	f.templates = []types.RunTemplate{{ID: uuid.New(), Name: "deploy", Description: "ships the app"}}
	srv, _ := assistantSessionServer(t, f)
	person := "sub-reuse-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	const body = `{"purpose":"compose","target":{"kind":"template"}}`
	w := doSSO(t, srv, http.MethodPost, "/api/v1/assistant/preview", cookie, body)
	var preview types.AssistantPreview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &preview) != nil || len(preview.Sections) == 0 {
		t.Fatalf("preview = %d %s", w.Code, w.Body)
	}
	run := f.seedRun(t, person)
	old := assistantLiveSession(person, &run, bind)
	f.seed(old, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)},
		types.AssistantEvent{Seq: 2, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})

	type polled struct {
		code int
		turn types.AssistantTurn
	}
	done := make(chan polled, 1)
	go func() {
		ctx := context.WithValue(context.Background(), claimsCtxKey{}, &identity.Claims{RunID: run})
		r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/assistant/turns?after=2", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleAssistantTurns(rec, r)
		var p polled
		p.code = rec.Code
		_ = json.Unmarshal(rec.Body.Bytes(), &p.turn)
		done <- p
	}()
	time.Sleep(time.Second) // the poll is open and waiting

	w = doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie,
		`{"purpose":"compose","target":{"kind":"template"},"preview_digest":"`+preview.Digest+`"}`)
	var created assistantSessionView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if created.RunID == nil || *created.RunID != run || created.ID == old.ID {
		t.Fatalf("create = %+v, want a new session on run %s", created, run)
	}
	if got := f.session(old.ID); got.Live() || got.EndReason != types.AssistantEndReplaced {
		t.Errorf("old session = %s/%s, want ended as replaced", got.State, got.EndReason)
	}
	select {
	case p := <-done:
		if p.code != http.StatusOK || p.turn.Kind != types.AssistantTurnReset || p.turn.SessionID != created.ID {
			t.Fatalf("the open poll answered %d %+v, want a reset for session %s", p.code, p.turn, created.ID)
		}
		got, _ := json.Marshal(p.turn.Records)
		want, _ := json.Marshal(preview.Sections)
		if string(got) != string(want) {
			t.Errorf("the reset's records = %s, want the preview's %s", got, want)
		}
	case <-time.After(assistantLongPoll):
		t.Fatal("the open poll never answered")
	}
}

// A create with the admin token alone is refused before anything is read; a preview made stale by one record byte,
// or by availability choosing another provider, answers 409 assistant_preview_stale, and a new preview names the
// provider now serving.
func TestAssistantCreateRefusals(t *testing.T) {
	site, _ := assistantTwoProviders()
	f := newAssistantFake(site)
	f.templates = []types.RunTemplate{{ID: uuid.New(), Name: "deploy", Description: "ships the app"}}
	srv, _ := assistantSessionServer(t, f)
	const target = `"purpose":"compose","target":{"kind":"template"}`
	wantReason(t, do(t, srv, http.MethodPost, "/api/v1/assistant/sessions", adminToken, `{`+target+`,"preview_digest":"x"}`), http.StatusForbidden, reasonAssistantRoleDenied)
	if f.reads() != 0 || len(f.sessions) != 0 {
		t.Fatalf("the admin token alone read %d sign-in records and made %d sessions", f.reads(), len(f.sessions))
	}

	person := "sub-stale-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	previewOf := func() types.AssistantPreview {
		w := doSSO(t, srv, http.MethodPost, "/api/v1/assistant/preview", cookie, `{`+target+`}`)
		var p types.AssistantPreview
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil {
			t.Fatalf("preview = %d %s", w.Code, w.Body)
		}
		return p
	}
	first := previewOf()
	f.templates[0].Description = "ships the apq"
	wantReason(t, doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie, `{`+target+`,"preview_digest":"`+first.Digest+`"}`),
		http.StatusConflict, reasonAssistantPreviewStale)

	second := previewOf()
	f.site.Assistant.Providers = f.site.Assistant.Providers[1:] // availability now picks b; every record byte is the same
	wantReason(t, doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie, `{`+target+`,"preview_digest":"`+second.Digest+`"}`),
		http.StatusConflict, reasonAssistantPreviewStale)
	third := previewOf()
	if third.Provider != "Provider b" || third.Digest == second.Digest {
		t.Errorf("a new preview = %s %s, want provider b and another digest", third.Provider, third.Digest)
	}
	if len(f.sessions) != 0 {
		t.Errorf("a refused create made %d sessions", len(f.sessions))
	}
}

// The person's run limit is at_run_limit; a placement denial answers as the scan launch answers it, never as a
// run limit.
func TestAssistantLaunchRefusal(t *testing.T) {
	srv := &Server{}
	ref := srv.assistantLaunchRefusal(fmt.Errorf("%w: max_concurrent_runs 2", errRecordCeilingLimit))
	if ref.status != http.StatusConflict || ref.reason != reasonAssistantAtRunLimit || ref.custom != nil {
		t.Errorf("run limit = %+v, want 409 %s", ref, reasonAssistantAtRunLimit)
	}
	other := srv.assistantLaunchRefusal(fmt.Errorf("boom"))
	if other.reason == reasonAssistantAtRunLimit || other.custom == nil {
		t.Errorf("another launch error = %+v, want the scan launch's answer, never at_run_limit", other)
	}
}

// Another person's session answers 404 on every {id} route, exactly as a missing one does, and is left as it was:
// no event, no draft, still live.
func TestAssistantAnotherPersonsSessionIsNotFound(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	owner, other := "sub-owner-"+uuid.NewString(), "sub-other-"+uuid.NewString()
	s := assistantLiveSession(owner, nil, bind)
	f.seed(s)
	cookie := ssoSession(t, other, other+"@corp.example", oidc.RoleUser)
	for _, c := range []struct{ method, tail, body string }{
		{http.MethodPost, "/messages", `{"text":"hello"}`},
		{http.MethodPost, "/edits", `{"draft":{"x":1},"changed":[]}`},
		{http.MethodGet, "/events", ""},
		{http.MethodDelete, "", ""},
	} {
		wantReason(t, doSSO(t, srv, c.method, assistantPath(s.ID, c.tail), cookie, c.body), http.StatusNotFound, reasonAssistantSessionNotFound)
		wantReason(t, doSSO(t, srv, c.method, assistantPath(uuid.New(), c.tail), cookie, c.body), http.StatusNotFound, reasonAssistantSessionNotFound)
	}
	got := f.session(s.ID)
	if !got.Live() || len(got.Draft) != 0 || len(f.eventsOf(s.ID)) != 0 {
		t.Errorf("another person's calls changed the session: %s, draft %q, %d events", got.State, got.Draft, len(f.eventsOf(s.ID)))
	}
}

// A DELETE whose run stop fails answers 500 with the session ended and the run still running; a second DELETE
// of the ended session stops the run. An end the store refuses answers 500 and leaves the session live.
func TestAssistantDeleteFinishesTheRunStop(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-stop-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	run := f.seedRun(t, person)
	s := assistantLiveSession(person, &run, bind)
	f.seed(s)
	// The owner check reads the run first; every read after it, the stop's among them, fails.
	f.setRunRead(nil, func() { f.setRunRead(fmt.Errorf("store down"), nil) })
	wantReason(t, doSSO(t, srv, http.MethodDelete, assistantPath(s.ID, ""), cookie, ""), http.StatusInternalServerError, reasonInternalError)
	if got := f.session(s.ID); got.Live() {
		t.Errorf("the session = %s after the first DELETE, want ended", got.State)
	}
	if got := f.runState(t, run); got != types.RunRunning {
		t.Errorf("the run = %s after a stop that could not read it, want RUNNING", got)
	}
	f.setRunRead(nil, nil)
	if w := doSSO(t, srv, http.MethodDelete, assistantPath(s.ID, ""), cookie, ""); w.Code != http.StatusNoContent {
		t.Fatalf("the second DELETE = %d %s, want 204", w.Code, w.Body)
	}
	if got := f.runState(t, run); got != types.RunKilled {
		t.Errorf("the run = %s after the second DELETE, want KILLED", got)
	}

	t.Run("a replaced session whose run's live session cannot be read", func(t *testing.T) {
		run := f.seedRun(t, person)
		old := assistantLiveSession(person, &run, bind)
		old.State, old.EndReason = types.AssistantSessionEnded, types.AssistantEndReplaced
		f.seed(old)
		f.seed(assistantLiveSession(person, &run, bind))
		f.amu.Lock()
		f.liveForRunErr = fmt.Errorf("store down")
		f.amu.Unlock()
		wantReason(t, doSSO(t, srv, http.MethodDelete, assistantPath(old.ID, ""), cookie, ""), http.StatusInternalServerError, reasonInternalError)
		f.amu.Lock()
		f.liveForRunErr = nil
		f.amu.Unlock()
		if got := f.runState(t, run); got != types.RunRunning {
			t.Errorf("the replacement's run = %s after a failed read, want RUNNING", got)
		}
		if w := doSSO(t, srv, http.MethodDelete, assistantPath(old.ID, ""), cookie, ""); w.Code != http.StatusNoContent {
			t.Errorf("the repeat DELETE with the read back = %d %s, want 204", w.Code, w.Body)
		}
		if got := f.runState(t, run); got != types.RunRunning {
			t.Errorf("the replacement's run = %s after the repeat DELETE, want RUNNING", got)
		}
	})

	t.Run("a DELETE another path ended first", func(t *testing.T) {
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		f.seed(s)
		f.amu.Lock()
		f.endLost = true
		f.amu.Unlock()
		w := doSSO(t, srv, http.MethodDelete, assistantPath(s.ID, ""), cookie, "")
		f.amu.Lock()
		f.endLost = false
		f.amu.Unlock()
		if w.Code != http.StatusNoContent {
			t.Fatalf("the DELETE = %d %s, want 204", w.Code, w.Body)
		}
		if got := f.runState(t, run); got != types.RunKilled {
			t.Errorf("the run = %s after a DELETE that lost the end, want KILLED", got)
		}
	})

	t.Run("an end the store refuses", func(t *testing.T) {
		run := f.seedRun(t, person)
		s := assistantLiveSession(person, &run, bind)
		f.seed(s)
		f.amu.Lock()
		f.endErr = fmt.Errorf("store down")
		f.amu.Unlock()
		wantReason(t, doSSO(t, srv, http.MethodDelete, assistantPath(s.ID, ""), cookie, ""), http.StatusInternalServerError, reasonInternalError)
		if got := f.session(s.ID); !got.Live() {
			t.Errorf("the session = %s after a refused end, want live", got.State)
		}
		if got := f.runState(t, run); got != types.RunRunning {
			t.Errorf("the run = %s after a refused end, want RUNNING", got)
		}
	})
}

// A stop whose kill loses the state race to a dispatch step reads the run again and kills it; one that loses on
// every attempt answers an error and leaves the run as it is.
func TestAssistantStopRetriesALostStateRace(t *testing.T) {
	f := newAssistantFake(types.SiteConfig{})
	srv, _ := assistantSessionServer(t, f)
	ctx := context.Background()
	seed := func(state types.RunState) uuid.UUID {
		run, err := f.CreateRun(ctx, types.AgentRun{ID: uuid.New(), CreatedBy: "sub-race", State: state, CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	run := seed(types.RunStarting)
	flips := 0
	f.setRunRead(nil, func() {
		if flips == 0 {
			flips++
			if ok, err := f.integStore.UpdateRunStateIf(ctx, run, types.RunStarting, types.RunRunning); !ok || err != nil {
				t.Errorf("the dispatch step = %v, %v", ok, err)
			}
		}
	})
	if err := srv.stopAssistantRun(ctx, run); err != nil {
		t.Fatalf("a stop that lost one race = %v, want nil", err)
	}
	if got := f.runState(t, run); got != types.RunKilled || flips != 1 {
		t.Errorf("the run = %s after %d lost races, want KILLED after 1", got, flips)
	}

	busy := seed(types.RunStarting)
	f.setRunRead(nil, func() {
		from, to := types.RunStarting, types.RunRunning
		if f.runState(t, busy) == types.RunRunning {
			from, to = to, from
		}
		if _, err := f.integStore.UpdateRunStateIf(ctx, busy, from, to); err != nil {
			t.Error(err)
		}
	})
	if err := srv.stopAssistantRun(ctx, busy); err == nil {
		t.Error("a stop that lost every race = nil, want an error")
	}
	if got := f.runState(t, busy); got.IsTerminal() {
		t.Errorf("the run = %s after a stop that never won, want it left running", got)
	}
	f.setRunRead(nil, nil)
}

// A provider that leaves prompt inspection to its gateway never serves a create: with every marked provider
// deferring, the create is refused before any session or run exists.
func TestAssistantCreateRefusesADeferringProvider(t *testing.T) {
	site, _ := assistantTwoProviders()
	for i := range site.ModelProviders.Providers {
		site.ModelProviders.Providers[i].GatewayIdentity = &types.ModelProviderGatewayIdentity{Inspection: types.GatewayInspectionGateway}
	}
	f := newAssistantFake(site)
	f.templates = []types.RunTemplate{{ID: uuid.New(), Name: "deploy"}}
	srv, _ := assistantSessionServer(t, f)
	person := "sub-defer-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie, `{"purpose":"compose","target":{"kind":"template"},"preview_digest":"x"}`)
	wantReason(t, w, http.StatusConflict, reasonAssistantNoProvider)
	if len(f.sessions) != 0 {
		t.Errorf("a refused create made %d sessions", len(f.sessions))
	}
	if ref := refuseAssistantDeferral(site.ModelProviders.Providers[0]); ref == nil || ref.reason != reasonAssistantDefersInspection {
		t.Errorf("the create's own deferral check = %+v, want %s", ref, reasonAssistantDefersInspection)
	}
}

// A run that ended early is run_ended however late its session is read; one that lived out its lifetime is
// max_lifetime, and so is a live-looking run read past it.
func TestAssistantRunEndReasonMeasuresTheRunsOwnEnd(t *testing.T) {
	created := time.Now().Add(-6 * time.Hour)
	early, full := created.Add(10*time.Minute), created.Add(assistantRunLifetimeSec*time.Second)
	late := time.Now()
	for _, c := range []struct {
		name  string
		ended *time.Time
		want  string
	}{
		{"ended at minute ten, read hours later", &early, types.AssistantEndRunEnded},
		{"ended at its lifetime", &full, types.AssistantEndMaxLifetime},
		{"no end time, read past its lifetime", nil, types.AssistantEndMaxLifetime},
	} {
		if got := assistantRunEndReason(types.AgentRun{CreatedAt: created, EndedAt: c.ended}, late); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// assistantRereadFails is assistantFake whose session reads fail after the first.
type assistantRereadFails struct {
	*assistantFake
	reads int
}

func (f *assistantRereadFails) GetAssistantSession(ctx context.Context, id uuid.UUID, principal string) (types.AssistantSession, error) {
	if f.reads++; f.reads > 1 {
		return types.AssistantSession{}, errors.New("store down")
	}
	return f.assistantFake.GetAssistantSession(ctx, id, principal)
}

// A session read again after its lazy end, and failing, answers 500: it is never served as the person's session.
func TestAssistantFailedRereadAfterALazyEndIsNotServed(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := &assistantRereadFails{assistantFake: newAssistantFake(site)}
	h := newHarness(t)
	cfg := baseTestConfig(h, f)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Runner = &fakeRunner{}
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.MaskRegistry = secretmask.NewRegistry()
	srv := New(cfg)
	person := "sub-reread-" + uuid.NewString()
	s := assistantLiveSession(person, nil, bind)
	s.CreatedAt = srv.cfg.Now().Add(-assistantBuildFilesWindow - time.Minute) // fetching past its window: ended lazily
	f.seed(s)
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	wantReason(t, doSSO(t, srv, http.MethodDelete, assistantPath(s.ID, ""), cookie, ""), http.StatusInternalServerError, reasonInternalError)
}
