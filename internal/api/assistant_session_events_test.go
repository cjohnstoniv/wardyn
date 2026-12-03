// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A person holds at most assistantStreamsPerPerson streams and long-polls; a release frees one, and another person
// is not held by the first one's count.
func TestAssistantStreamCap(t *testing.T) {
	var l assistantLive
	assistantStreamTake := l.take
	person, other := "sub-streams-"+uuid.NewString(), "sub-streams-"+uuid.NewString()
	var releases []func()
	for i := 0; i < assistantStreamsPerPerson; i++ {
		release, ok := assistantStreamTake(person)
		if !ok {
			t.Fatalf("stream %d refused under the cap", i+1)
		}
		releases = append(releases, release)
	}
	if _, ok := assistantStreamTake(person); ok {
		t.Fatal("a stream over the cap was taken")
	}
	release, ok := assistantStreamTake(other)
	if !ok {
		t.Fatal("another person was held by the first one's streams")
	}
	release()
	releases[0]()
	again, ok := assistantStreamTake(person)
	if !ok {
		t.Fatal("a released slot was not freed")
	}
	again()
	for _, r := range releases[1:] {
		r()
	}
}

// Over the cap the events route answers 429 before it streams, and a plain long-poll is counted as a stream is.
func TestAssistantStreamOverTheCapIsRefused(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-cap-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	s := assistantLiveSession(person, nil, bind)
	f.seed(s)
	for i := 0; i < assistantStreamsPerPerson; i++ {
		release, ok := srv.assistantLive.take(person)
		if !ok {
			t.Fatal("could not hold the cap")
		}
		defer release()
	}
	r := httptest.NewRequest(http.MethodGet, assistantPath(s.ID, "/events"), nil)
	r.Header.Set("Accept", "text/event-stream")
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	wantReason(t, w, http.StatusTooManyRequests, reasonAssistantRateLimited)
	wantReason(t, doSSO(t, srv, http.MethodGet, assistantPath(s.ID, "/events"), cookie, ""), http.StatusTooManyRequests, reasonAssistantRateLimited)
}

// A wake ends every wait on its id and no other; a release after the wake, or with none, leaves nothing behind.
func TestAssistantLiveWake(t *testing.T) {
	var l assistantLive
	a, b := uuid.New(), uuid.New()
	wa, ra := l.watch(a)
	wa2, ra2 := l.watch(a)
	wb, rb := l.watch(b)
	l.wake(a, uuid.Nil)
	for i, ch := range []<-chan struct{}{wa, wa2} {
		select {
		case <-ch:
		default:
			t.Errorf("wait %d on the woken id did not end", i)
		}
	}
	select {
	case <-wb:
		t.Error("a wait on another id ended")
	default:
	}
	ra()
	ra2()
	rb()
	if n := len(l.waits); n != 0 {
		t.Errorf("%d waits left after every release", n)
	}
}

// An open long-poll answers when the person's message is stored, long before its deadline: it waits for the
// session's wake, not for a timer that reads the store.
func TestAssistantLongPollAnswersOnTheWake(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-wake-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	s := assistantStartedNoRun(assistantLiveSession(person, nil, bind))
	f.seed(s)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- doSSO(t, srv, http.MethodGet, assistantPath(s.ID, "/events"), cookie, "") }()
	time.Sleep(time.Second) // the poll has read the store and is waiting
	start := time.Now()
	if w := doSSO(t, srv, http.MethodPost, assistantPath(s.ID, "/messages"), cookie, `{"text":"hello"}`); w.Code != http.StatusAccepted {
		t.Fatalf("message = %d %s", w.Code, w.Body)
	}
	select {
	case w := <-done:
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), types.AssistantEventUserMessage) {
			t.Fatalf("the open poll answered %d %s, want the message", w.Code, w.Body)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("the poll answered %s after the message", d)
		}
	case <-time.After(assistantLongPoll / 2):
		t.Fatal("the open poll did not answer on the wake")
	}
}

// A reconnect's Last-Event-ID moves the start past the cursor, never before it; a header that is not a number is
// ignored.
func TestAssistantStreamAfterReadsLastEventID(t *testing.T) {
	cases := []struct {
		header string
		after  int64
		want   int64
	}{
		{"", 3, 3},
		{"9", 3, 9},
		{"2", 3, 3},
		{"x", 3, 3},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.header != "" {
			r.Header.Set("Last-Event-ID", c.header)
		}
		if got := assistantStreamAfter(r, c.after); got != c.want {
			t.Errorf("Last-Event-ID %q after %d = %d, want %d", c.header, c.after, got, c.want)
		}
	}
}

// afterFirstRead runs then once, after the first read a step makes, while a long-poll with nothing to answer yet
// waits. split counts reads of the session or its events apart from ReadAssistantEvents, which a step never makes:
// each answer is one read.
type afterFirstRead struct {
	store.AssistantSessionStore
	once  sync.Once
	then  func()
	split int
}

func (a *afterFirstRead) ReadAssistantEvents(ctx context.Context, session uuid.UUID, principal string, after int64, limit int) (store.AssistantEventsPage, error) {
	page, err := a.AssistantSessionStore.ReadAssistantEvents(ctx, session, principal, after, limit)
	a.once.Do(a.then)
	return page, err
}

func (a *afterFirstRead) GetAssistantSession(ctx context.Context, id uuid.UUID, principal string) (types.AssistantSession, error) {
	a.split++
	return a.AssistantSessionStore.GetAssistantSession(ctx, id, principal)
}

func (a *afterFirstRead) FindAssistantEvents(ctx context.Context, session uuid.UUID, f store.AssistantEventFilter) ([]types.AssistantEvent, error) {
	a.split++
	return a.AssistantSessionStore.FindAssistantEvents(ctx, session, f)
}

// assistantNow is a deadline or beat that has already passed.
func assistantNow() <-chan time.Time {
	c := make(chan time.Time)
	close(c)
	return c
}

// assistantPollAnswer is a long-poll's answer as the console reads it, or its refusal's reason.
type assistantPollAnswer struct {
	Events  []assistantEventView `json:"events"`
	State   string               `json:"state"`
	Letters map[string]string    `json:"letters"`
	Reason  string               `json:"reason"`
}

// assistantPoll runs one long-poll step from after with its deadline passed, and reads its answer.
func assistantPoll(t *testing.T, srv *Server, ss store.AssistantSessionStore, s types.AssistantSession, after int64) (int, assistantPollAnswer, string) {
	t.Helper()
	w := httptest.NewRecorder()
	if !srv.assistantPollStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, after, assistantNow()) {
		t.Fatal("the poll did not answer")
	}
	var a assistantPollAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("poll answer %d %s: %v", w.Code, w.Body, err)
	}
	return w.Code, a, w.Body.String()
}

// assistantStreamRun runs stream steps from after, with no hold and a beat always due, until one stops it, and
// returns what it wrote and where its cursor ended.
func assistantStreamRun(t *testing.T, srv *Server, ss store.AssistantSessionStore, s types.AssistantSession, after int64) (string, int64) {
	t.Helper()
	w := httptest.NewRecorder()
	st := assistantStreamState{rc: http.NewResponseController(w), after: after}
	for i := 0; srv.assistantStreamStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, &st, nil, assistantNow()); i++ {
		if i == 4 {
			t.Fatal("the stream did not stop")
		}
	}
	return w.Body.String(), st.after
}

// assistantFinalWhileWaiting seeds a live session holding `before` events, all read, and a store on which the
// assistant's final reply is stored, and the session ended, after the step's first read.
func assistantFinalWhileWaiting(t *testing.T, before int) (*Server, types.AssistantSession, *afterFirstRead) {
	t.Helper()
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	s := assistantStartedNoRun(assistantLiveSession("sub-final-"+uuid.NewString(), nil, bind))
	f.seed(s)
	ctx := context.Background()
	for i := 0; i < before; i++ {
		if _, err := f.AppendAssistantEvent(ctx, s.ID, types.AssistantEventText, []byte(`{"text":"earlier"}`)); err != nil {
			t.Fatal(err)
		}
	}
	return srv, s, &afterFirstRead{AssistantSessionStore: f, then: func() {
		if _, err := f.AppendAssistantEvent(ctx, s.ID, types.AssistantEventText, []byte(`{"text":"the final reply"}`)); err != nil {
			t.Errorf("final reply: %v", err)
		}
		if _, _, err := f.EndAssistantSession(ctx, s.ID, types.AssistantEndIdle); err != nil {
			t.Errorf("end: %v", err)
		}
	}}
}

// A reply stored and the session ended while a long-poll waits come in the deadline's answer, together: an answer
// that says ended holds the final reply, since its state and its page are one read.
func TestAssistantLongPollHoldsAReplyStoredJustBeforeTheEnd(t *testing.T) {
	for _, before := range []int{0, 2} {
		srv, s, ss := assistantFinalWhileWaiting(t, before)
		code, a, body := assistantPoll(t, srv, ss, s, int64(before))
		if n := len(a.Events); code != http.StatusOK || a.State != types.AssistantSessionEnded || n != 1 || !strings.Contains(string(a.Events[0].Payload), "the final reply") {
			t.Errorf("%d earlier: %d %s, want the final reply with the ended state", before, code, body)
		}
		if ss.split != 0 {
			t.Errorf("%d earlier: %d reads apart from the page", before, ss.split)
		}
	}
}

// The stream writes that reply before it closes on the end.
func TestAssistantStreamWritesAReplyStoredJustBeforeTheEnd(t *testing.T) {
	for _, before := range []int{0, 2} {
		srv, s, ss := assistantFinalWhileWaiting(t, before)
		got, at := assistantStreamRun(t, srv, ss, s, int64(before))
		if !strings.Contains(got, "the final reply") || at != int64(before+1) || ss.split != 0 {
			t.Errorf("%d earlier: the stream wrote %q up to %d (%d reads apart from the page), want the final reply", before, got, at, ss.split)
		}
	}
}

// assistantReaders is a person's live session, its letters naming someone, and another person's live session that
// letters the first person, both with nothing stored yet.
type assistantReaders struct {
	srv          *Server
	f            *assistantFake
	mine, theirs types.AssistantSession
}

func assistantRetainedReaders(t *testing.T) assistantReaders {
	t.Helper()
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-erased-" + uuid.NewString()
	mine := assistantStartedNoRun(assistantLiveSession(person, nil, bind))
	mine.PersonLetters = map[string]string{"Person A": "alice@corp.example"}
	theirs := assistantStartedNoRun(assistantLiveSession("sub-other-"+uuid.NewString(), nil, bind))
	theirs.PersonLetters = map[string]string{"Person A": strings.ToUpper(person), "Person B": "kim@example.com"}
	f.seed(mine)
	f.seed(theirs)
	return assistantReaders{srv: srv, f: f, mine: mine, theirs: theirs}
}

// keepAndErase stores a tool result and a proposal on the person's session, which an erasure keeps, and erases them.
func (rd assistantReaders) keepAndErase(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{types.AssistantEventToolResult, types.AssistantEventProposal} {
		if _, err := rd.f.AppendAssistantEvent(ctx, rd.mine.ID, kind, []byte(`{"text":"retained"}`)); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if _, _, err := rd.f.EraseAssistantSessionPersonalFields(ctx, []string{rd.mine.Principal}); err != nil {
		t.Errorf("erase: %v", err)
	}
}

// The ways an open reader loses its session: an erasure before its read, an erasure while it waits with nothing
// yet to answer, and a read that fails. lose does what comes before the read and returns what comes after it; want
// is the long-poll's answer.
var assistantReaderLosses = []struct {
	name string
	lose func(t *testing.T, rd assistantReaders) func()
	want int
}{
	{"erased before the read", func(t *testing.T, rd assistantReaders) func() {
		rd.keepAndErase(t)
		return func() {}
	}, http.StatusNotFound},
	{"erased while the reader waits", func(t *testing.T, rd assistantReaders) func() {
		return func() { rd.keepAndErase(t) }
	}, http.StatusNotFound},
	{"the read fails", func(_ *testing.T, rd assistantReaders) func() {
		rd.f.sessReadErr = errors.New("store down")
		return func() {}
	}, http.StatusInternalServerError},
}

// A long-poll whose person loses the session hands them nothing it held: none of the events an erasure keeps, and
// none of the letters it cleared, at once or at the deadline. A session they no longer own is the missing-session
// refusal and a read that fails is 500.
func TestAssistantLongPollGivesALostSessionNothing(t *testing.T) {
	for _, c := range assistantReaderLosses {
		rd := assistantRetainedReaders(t)
		ss := &afterFirstRead{AssistantSessionStore: rd.f, then: c.lose(t, rd)}
		for i := 0; i < 2; i++ {
			code, a, body := assistantPoll(t, rd.srv, ss, rd.mine, 0)
			if code != c.want || len(a.Events) != 0 || a.Letters != nil || strings.Contains(body, "retained") || strings.Contains(body, "alice@corp.example") {
				t.Errorf("%s: poll %d = %d %s, want %d and nothing the session held", c.name, i+1, code, body, c.want)
			}
			if c.want == http.StatusNotFound && a.Reason != reasonAssistantSessionNotFound {
				t.Errorf("%s: poll %d refused as %q, want %q", c.name, i+1, a.Reason, reasonAssistantSessionNotFound)
			}
		}
		if ss.split != 0 {
			t.Errorf("%s: %d reads apart from the page", c.name, ss.split)
		}
	}
}

// The letters a long-poll answers are the ones the session holds as it answers: an erasure while another person's
// poll waits turns the erased person's address in that person's session into the marker, and the deadline's answer
// carries the marker, not the address.
func TestAssistantLongPollAnswersTheLettersAnErasureLeft(t *testing.T) {
	rd := assistantRetainedReaders(t)
	ss := &afterFirstRead{AssistantSessionStore: rd.f, then: func() { rd.keepAndErase(t) }}
	code, a, body := assistantPoll(t, rd.srv, ss, rd.theirs, 0)
	want := map[string]string{"Person A": types.AssistantErasedPrincipal, "Person B": "kim@example.com"}
	if code != http.StatusOK || a.State != rd.theirs.State || len(a.Events) != 0 || !maps.Equal(a.Letters, want) {
		t.Errorf("the other person's poll = %d %s, want state %s and letters %v", code, body, rd.theirs.State, want)
	}
	if strings.Contains(strings.ToLower(body), strings.ToLower(rd.mine.Principal)) {
		t.Errorf("the answer names the erased person: %s", body)
	}
	if ss.split != 0 {
		t.Errorf("%d reads apart from the page", ss.split)
	}
}

// A stream whose person loses the session stops before it writes anything the session held.
func TestAssistantStreamGivesALostSessionNothing(t *testing.T) {
	for _, c := range assistantReaderLosses {
		rd := assistantRetainedReaders(t)
		ss := &afterFirstRead{AssistantSessionStore: rd.f, then: c.lose(t, rd)}
		if got, at := assistantStreamRun(t, rd.srv, ss, rd.mine, 0); got != "" || at != 0 || ss.split != 0 {
			t.Errorf("%s: the stream wrote %q up to %d (%d reads apart from the page), want nothing", c.name, got, at, ss.split)
		}
	}
}
