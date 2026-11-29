// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// startOrderStore is the repository draft's store with the hooks a start-order test needs: the next live-session
// read, once armed, waits until release is closed (held is closed when it waits); liveFailFrom fails every live-session
// read from that call on (counting from 1); afterLive runs once a live-session read has answered; before runs ahead
// of a replace, a create or a fetching expiry.
type startOrderStore struct {
	*buildFilesStore
	armed         atomic.Bool
	held, release chan struct{}
	liveCalls     atomic.Int32
	liveFailFrom  int32
	afterLive     func()
	beforeReplace func(old uuid.UUID)
	beforeCreate  func()
	beforeExpire  func(id uuid.UUID)
}

func (s *startOrderStore) LiveAssistantSession(ctx context.Context, principal string, purpose types.AssistantPurpose) (types.AssistantSession, error) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.held)
		<-s.release
	}
	if n := s.liveCalls.Add(1); s.liveFailFrom > 0 && n >= s.liveFailFrom {
		return types.AssistantSession{}, errors.New("store down")
	}
	sess, err := s.buildFilesStore.LiveAssistantSession(ctx, principal, purpose)
	if s.afterLive != nil {
		s.afterLive()
	}
	return sess, err
}

func (s *startOrderStore) ReplaceAssistantSession(ctx context.Context, old uuid.UUID, n types.AssistantSession, reset []byte) (types.AssistantSession, *uuid.UUID, error) {
	if s.beforeReplace != nil {
		s.beforeReplace(old)
	}
	return s.buildFilesStore.ReplaceAssistantSession(ctx, old, n, reset)
}

func (s *startOrderStore) CreateAssistantSession(ctx context.Context, n types.AssistantSession) (types.AssistantSession, error) {
	if s.beforeCreate != nil {
		s.beforeCreate()
	}
	return s.buildFilesStore.CreateAssistantSession(ctx, n)
}

func (s *startOrderStore) ExpireAssistantFetching(ctx context.Context, id uuid.UUID, cutoff time.Time) (bool, error) {
	if s.beforeExpire != nil {
		s.beforeExpire(id)
	}
	return s.buildFilesStore.ExpireAssistantFetching(ctx, id, cutoff)
}

// startOrderEnv is a build-files env on a startOrderStore, with its preview digest read.
type startOrderEnv struct {
	*buildFilesEnv
	so     *startOrderStore
	digest string
}

func newStartOrderEnv(t *testing.T) *startOrderEnv {
	t.Helper()
	e := newBuildFilesEnv(t, buildFile("go.mod", "module widgets\n"))
	so := &startOrderStore{buildFilesStore: e.st, held: make(chan struct{}), release: make(chan struct{})}
	e.srv.cfg.Store = so
	return &startOrderEnv{buildFilesEnv: e, so: so, digest: e.digest(t)}
}

// expectedMember is the expected_previous member of a create body: "-" omits it, anything else is sent as given.
func expectedMember(v string) string {
	if v == "-" {
		return ""
	}
	return `,"expected_previous":"` + v + `"`
}

// start is a plain Start, without a repository.
func (e *startOrderEnv) start(t *testing.T, expected string) *httptest.ResponseRecorder {
	t.Helper()
	return e.post(t, `{`+buildFilesTarget+`,"preview_digest":"`+e.digest+`"`+expectedMember(expected)+`}`)
}

func startCreated(t *testing.T, w *httptest.ResponseRecorder) assistantSessionView {
	t.Helper()
	var v assistantSessionView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &v) != nil {
		t.Fatalf("create = %d %s, want 201", w.Code, w.Body)
	}
	return v
}

// startStale checks the 409 of a stale start and the live session it names (uuid.Nil: none).
func startStale(t *testing.T, w *httptest.ResponseRecorder, live uuid.UUID) {
	t.Helper()
	b := wantReason(t, w, http.StatusConflict, reasonAssistantSessionStartStale)
	want := ""
	if live != uuid.Nil {
		want = live.String()
	}
	if b.LiveSessionID != want {
		t.Fatalf("stale start names %q, want %q: %s", b.LiveSessionID, want, w.Body)
	}
}

// onlyEnded fails when a session other than those named is ended.
func (e *startOrderEnv) onlyEnded(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	e.f.amu.Lock()
	defer e.f.amu.Unlock()
	for id, s := range e.f.sessions {
		if !s.Live() && !containsUUID(ids, id) {
			t.Errorf("session %s ended as %s, want it untouched", id, s.EndReason)
		}
	}
}

func containsUUID(ids []uuid.UUID, id uuid.UUID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// age puts the fetching session past the window the person has to confirm it.
func (e *startOrderEnv) age(id uuid.UUID) {
	e.f.amu.Lock()
	defer e.f.amu.Unlock()
	s := e.f.sessions[id]
	s.CreatedAt = time.Now().Add(-assistantBuildFilesWindow - time.Minute)
	e.f.sessions[id] = s
}

// (a) Start A is held before its lookup, start B replaces the session both expected, then A is released: A answers
// the stale start naming B, and B and its run stay live. Then each state of the field: X live replaces, "" or
// another id with a session live refuses, X with nothing live creates, omitted replaces as before the field.
func TestAssistantLateStartNeverEndsANewerSession(t *testing.T) {
	e := newStartOrderEnv(t)
	_, bind := assistantTwoProviders()
	run := e.f.seedRun(t, e.person)
	old := assistantLiveSession(e.person, &run, bind)
	e.f.seed(old, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventState, Payload: json.RawMessage(`{"state":"records","records":[]}`)})

	e.so.armed.Store(true)
	late := make(chan *httptest.ResponseRecorder, 1)
	go func() { late <- e.start(t, old.ID.String()) }()
	assistantWithin(t, e.so.held, "start A's lookup")
	b := startCreated(t, e.start(t, old.ID.String()))
	close(e.so.release)
	startStale(t, assistantWithin(t, late, "start A's answer"), b.ID)
	if got := e.f.session(b.ID); !got.Live() || got.RunID == nil || *got.RunID != run {
		t.Fatalf("B = %s on %v after A's late start, want live on run %s", got.State, got.RunID, run)
	}
	if got := e.f.runState(t, run); got.IsTerminal() {
		t.Fatalf("B's run = %s after A's late start, want live", got)
	}
	e.onlyEnded(t, old.ID)

	startStale(t, e.start(t, ""), b.ID)
	startStale(t, e.start(t, uuid.NewString()), b.ID)
	wantReason(t, e.start(t, "not-an-id"), http.StatusBadRequest, reasonInvalidRequestBody)
	e.onlyEnded(t, old.ID)
	c := startCreated(t, e.start(t, b.ID.String()))
	if got := e.f.session(b.ID); got.Live() || got.EndReason != types.AssistantEndReplaced {
		t.Errorf("B = %s/%s after a start that named it, want ended as replaced", got.State, got.EndReason)
	}
	d := startCreated(t, e.start(t, "-"))
	if got := e.f.session(c.ID); got.Live() || got.EndReason != types.AssistantEndReplaced {
		t.Errorf("C = %s/%s after a start with no expected session, want ended as replaced", got.State, got.EndReason)
	}
	if _, _, err := e.f.EndAssistantSession(context.Background(), d.ID, types.AssistantEndPerson); err != nil {
		t.Fatal(err)
	}
	startCreated(t, e.start(t, d.ID.String()))
}

// (a2) The same order on the repository path: B's fetching draft keeps its files, is not ended, and nothing is
// audited as ended or stopped; A's read is still audited.
func TestAssistantLateRepoStartKeepsTheNewerDraft(t *testing.T) {
	e := newStartOrderEnv(t)
	e.so.armed.Store(true)
	late := make(chan *httptest.ResponseRecorder, 1)
	go func() { late <- e.create(t, e.digest, expectedMember("")) }()
	assistantWithin(t, e.so.held, "start A's lookup")
	b := startCreated(t, e.create(t, e.digest, expectedMember("")))
	held := e.f.session(b.ID).Draft
	close(e.so.release)
	startStale(t, assistantWithin(t, late, "start A's answer"), b.ID)
	if got := e.f.session(b.ID); !got.Live() || got.State != types.AssistantSessionFetching || len(held) == 0 || string(got.Draft) != string(held) {
		t.Fatalf("B = %s holding %d bytes after A's late start, want fetching with its %d bytes", got.State, len(got.Draft), len(held))
	}
	e.onlyEnded(t)
	if rows := auditRowsOf(e.audit, assistantSessionEndAction); len(rows) != 0 {
		t.Errorf("end audit rows = %+v, want none", rows)
	}
	failures := 0
	for _, r := range auditRowsOf(e.audit, assistantBuildFilesFetchAction) {
		if r.Outcome == "failure" {
			failures++
		}
	}
	if failures != 1 {
		t.Errorf("A's read audited %d failures, want 1", failures)
	}
}

// (a3) A row that is not live never blocks a start that expected none: a session whose run ended is ended with its
// run's end reason, and a fetching row past its window expires; the start then creates. A race at the write answers
// the stale start naming the session that went live.
func TestAssistantStartPassesARowThatIsNotLive(t *testing.T) {
	e := newStartOrderEnv(t)
	_, bind := assistantTwoProviders()
	now := time.Now()
	dead, err := e.f.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: e.person, State: types.RunFailed, CreatedAt: now.Add(-time.Minute), EndedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	stale := assistantLiveSession(e.person, &dead.ID, bind)
	e.f.seed(stale)
	first := startCreated(t, e.start(t, ""))
	if got := e.f.session(stale.ID); got.Live() || got.EndReason != types.AssistantEndRunEnded {
		t.Errorf("the dead row = %s/%s, want ended as run_ended", got.State, got.EndReason)
	}

	f := newStartOrderEnv(t)
	fetching, _ := f.created(t)
	f.age(fetching.ID)
	startCreated(t, f.start(t, first.ID.String()))
	if got := f.f.session(fetching.ID); got.Live() || got.EndReason != types.AssistantEndIdle || len(got.Draft) != 0 {
		t.Errorf("the expired draft = %s/%s holding %d bytes, want ended as idle and cleared", got.State, got.EndReason, len(got.Draft))
	}

	g := newStartOrderEnv(t)
	run := g.f.seedRun(t, g.person)
	y := assistantLiveSession(g.person, &run, bind)
	g.so.beforeCreate = func() {
		g.so.beforeCreate = nil
		g.f.seed(y)
	}
	startStale(t, g.start(t, ""), y.ID)
	if !g.f.session(y.ID).Live() {
		t.Error("the session that went live in between was ended")
	}
}

// (a4) Confirm against expiry, at the start guard and at the lazy expiry of a session read: an expiry that wins ends
// the draft and its files and the start goes on; a confirmation that wins, on the same id or by a replace with a new
// id, keeps its session and run, and the start reads again and refuses naming it.
func TestAssistantFetchingExpiryKeepsAConfirmThatWon(t *testing.T) {
	_, bind := assistantTwoProviders()
	for _, c := range []struct {
		name    string
		confirm func(t *testing.T, e *startOrderEnv, id uuid.UUID) uuid.UUID // the confirmation that wins, answering the live id
	}{
		{"attached on the same id", func(t *testing.T, e *startOrderEnv, id uuid.UUID) uuid.UUID {
			if err := e.f.AttachAssistantRun(context.Background(), id, e.f.seedRun(t, e.person)); err != nil {
				t.Error(err)
			}
			return id
		}},
		{"replaced by a new id", func(t *testing.T, e *startOrderEnv, id uuid.UUID) uuid.UUID {
			run := e.f.seedRun(t, e.person)
			z := assistantLiveSession(e.person, &run, bind)
			if _, _, err := e.f.ReplaceAssistantSession(context.Background(), id, z, nil); err != nil {
				t.Error(err)
			}
			return z.ID
		}},
	} {
		t.Run("start guard, "+c.name, func(t *testing.T) {
			e := newStartOrderEnv(t)
			draft, _ := e.created(t)
			e.age(draft.ID)
			var live uuid.UUID
			e.so.beforeExpire = func(id uuid.UUID) { live = c.confirm(t, e, id) }
			w := e.start(t, "")
			startStale(t, w, live)
			if got := e.f.session(live); !got.Live() || got.RunID == nil || e.f.runState(t, *got.RunID).IsTerminal() {
				t.Errorf("the confirmed session = %s, want live on a live run", got.State)
			}
		})
		t.Run("session read, "+c.name, func(t *testing.T) {
			e := newStartOrderEnv(t)
			draft, _ := e.created(t)
			e.age(draft.ID)
			var live uuid.UUID
			e.so.beforeExpire = func(id uuid.UUID) { live = c.confirm(t, e, id) }
			doSSO(t, e.srv, http.MethodGet, assistantPath(draft.ID, "/events"), e.cookie, "")
			if got := e.f.session(live); !got.Live() || got.EndReason != "" {
				t.Errorf("the confirmed session = %s/%s after the read, want live", got.State, got.EndReason)
			}
		})
	}
	e := newStartOrderEnv(t)
	draft, _ := e.created(t)
	e.age(draft.ID)
	startCreated(t, e.start(t, ""))
	if got := e.f.session(draft.ID); got.Live() || got.EndReason != types.AssistantEndIdle || len(got.Draft) != 0 {
		t.Errorf("the expired draft = %s/%s holding %d bytes, want ended as idle and cleared", got.State, got.EndReason, len(got.Draft))
	}
}

// (a5) An ordinary End that wins the race without a successor leaves the stale start naming no session; a failed
// read again answers 503, not that empty 409.
func TestAssistantStaleRaceReadsTheLiveSessionAgain(t *testing.T) {
	_, bind := assistantTwoProviders()
	for _, failRead := range []bool{false, true} {
		e := newStartOrderEnv(t)
		run := e.f.seedRun(t, e.person)
		x := assistantLiveSession(e.person, &run, bind)
		e.f.seed(x)
		e.so.beforeReplace = func(old uuid.UUID) {
			if _, _, err := e.f.EndAssistantSession(context.Background(), old, types.AssistantEndPerson); err != nil {
				t.Error(err)
			}
			if failRead {
				e.so.liveFailFrom = e.so.liveCalls.Load() + 1
			}
		}
		w := e.start(t, x.ID.String())
		if failRead {
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("a failed read again = %d %s, want 503", w.Code, w.Body)
			}
			continue
		}
		startStale(t, w, uuid.Nil)
	}
}

// (a6) The clock ticks past a draft's window between the guard's reads while a confirmation attaches a run to the same
// id: the guard classifies the draft once, so the start refuses naming it, and the confirmed session is not ended.
func TestAssistantStartGuardClassifiesTheFetchingRowOnce(t *testing.T) {
	e := newStartOrderEnv(t)
	draft, _ := e.created(t)
	var tick atomic.Int32 // 0 real time; 1 the guard's first read, inside the window; 2 on, past it after the confirm
	e.srv.cfg.Now = func() time.Time {
		switch tick.Load() {
		case 0:
			return time.Now()
		case 1:
			tick.Store(2)
			return time.Now()
		}
		if tick.CompareAndSwap(2, 3) {
			if err := e.f.AttachAssistantRun(context.Background(), draft.ID, e.f.seedRun(t, e.person)); err != nil {
				t.Error(err)
			}
		}
		return time.Now().Add(assistantBuildFilesWindow + time.Minute)
	}
	e.so.afterLive = func() {
		e.so.afterLive = nil
		tick.Store(1)
	}
	startStale(t, e.start(t, ""), draft.ID)
	if got := e.f.session(draft.ID); !got.Live() || got.EndReason != "" {
		t.Errorf("the draft = %s/%s after a start at its window's edge, want live", got.State, got.EndReason)
	}
	e.onlyEnded(t)
}

// (a7) A start that names the expected session whose run has already ended, on both paths, ends it with its run's end
// reason, not as replaced, and creates; with the field omitted it is still ended as replaced.
func TestAssistantExpectedSessionWithAnEndedRunEndsNaturally(t *testing.T) {
	_, bind := assistantTwoProviders()
	for _, c := range []struct {
		name, expected, reason string
		repo                   bool
	}{
		{"plain", "x", types.AssistantEndRunEnded, false},
		{"repository", "x", types.AssistantEndRunEnded, true},
		{"plain, omitted", "-", types.AssistantEndReplaced, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newStartOrderEnv(t)
			now := time.Now()
			dead, err := e.f.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: e.person, State: types.RunFailed, CreatedAt: now.Add(-time.Minute), EndedAt: &now})
			if err != nil {
				t.Fatal(err)
			}
			x := assistantLiveSession(e.person, &dead.ID, bind)
			e.f.seed(x)
			expected := c.expected
			if expected == "x" {
				expected = x.ID.String()
			}
			if c.repo {
				startCreated(t, e.create(t, e.digest, expectedMember(expected)))
			} else {
				startCreated(t, e.start(t, expected))
			}
			if got := e.f.session(x.ID); got.Live() || got.EndReason != c.reason {
				t.Errorf("the session = %s/%s, want ended as %s", got.State, got.EndReason, c.reason)
			}
		})
	}
}

// (a8) A confirmation attaches and dispatches a run on the draft after a Start read it with none. The Start then
// replaces that session, on either entry: it stops the run the replaced row held, deliberately not reusing it, and
// its own session stays live.
func TestAssistantStartStopsTheRunAConfirmAttachedAfterItsRead(t *testing.T) {
	for _, repo := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "repository"}[repo], func(t *testing.T) {
			e := newStartOrderEnv(t)
			draft, _ := e.created(t)
			var confirmed uuid.UUID
			e.so.afterLive = func() {
				e.so.afterLive = nil
				confirmed = e.f.seedRun(t, e.person)
				if err := e.f.AttachAssistantRun(context.Background(), draft.ID, confirmed); err != nil {
					t.Error(err)
				}
			}
			var w *httptest.ResponseRecorder
			if repo {
				w = e.create(t, e.digest, expectedMember(draft.ID.String()))
			} else {
				w = e.start(t, draft.ID.String())
			}
			next := startCreated(t, w)
			if confirmed == uuid.Nil {
				t.Fatal("the confirmation never ran between the start's read and its write")
			}
			if got := e.f.runState(t, confirmed); !got.IsTerminal() {
				t.Errorf("the run the confirmation attached = %s after the start replaced its session, want stopped", got)
			}
			if got := e.f.session(next.ID); !got.Live() {
				t.Errorf("the start's own session = %s/%s, want live", got.State, got.EndReason)
			}
			if got := e.f.session(draft.ID); got.Live() || got.EndReason != types.AssistantEndReplaced {
				t.Errorf("the confirmed draft = %s/%s, want ended as replaced", got.State, got.EndReason)
			}
		})
	}
}
