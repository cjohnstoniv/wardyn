// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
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

// betweenReads runs between once, right after the first of a step's two reads of the session and its page,
// whichever the step makes first.
type betweenReads struct {
	store.AssistantSessionStore
	once    sync.Once
	between func()
}

func (b *betweenReads) GetAssistantSession(ctx context.Context, id uuid.UUID, principal string) (types.AssistantSession, error) {
	sess, err := b.AssistantSessionStore.GetAssistantSession(ctx, id, principal)
	b.once.Do(b.between)
	return sess, err
}

func (b *betweenReads) ListAssistantEvents(ctx context.Context, session uuid.UUID, principal string, after int64, limit int) ([]types.AssistantEvent, error) {
	evs, err := b.AssistantSessionStore.ListAssistantEvents(ctx, session, principal, after, limit)
	b.once.Do(b.between)
	return evs, err
}

// assistantFinalBetweenReads seeds a live session holding `before` events and a store on which the assistant's
// final reply is stored, and the session ended, between the step's two reads.
func assistantFinalBetweenReads(t *testing.T, before int) (*Server, types.AssistantSession, *betweenReads) {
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
	return srv, s, &betweenReads{AssistantSessionStore: f, between: func() {
		if _, err := f.AppendAssistantEvent(ctx, s.ID, types.AssistantEventText, []byte(`{"text":"the final reply"}`)); err != nil {
			t.Errorf("final reply: %v", err)
		}
		if _, err := f.EndAssistantSession(ctx, s.ID, types.AssistantEndIdle); err != nil {
			t.Errorf("end: %v", err)
		}
	}}
}

// A reply stored and the session ended between the long-poll's two reads is in the answer: an answer that says
// ended is never an earlier page, so the console, which stops reading at an ended short page, cannot lose it.
func TestAssistantLongPollHoldsAReplyStoredJustBeforeTheEnd(t *testing.T) {
	for _, before := range []int{0, 2} {
		srv, s, ss := assistantFinalBetweenReads(t, before)
		w := httptest.NewRecorder()
		if !srv.assistantPollStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, 0, time.After(5*time.Second)) {
			t.Fatalf("%d earlier: the poll did not answer", before)
		}
		var page struct {
			Events []assistantEventView `json:"events"`
			State  string               `json:"state"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("%d earlier: %v %s", before, err, w.Body)
		}
		if n := len(page.Events); n != before+1 || !strings.Contains(string(page.Events[n-1].Payload), "the final reply") {
			t.Errorf("%d earlier: state %s with %d events %s, want the final reply last", before, page.State, n, w.Body)
		}
	}
}

// The stream does not close on that end with the reply unwritten.
func TestAssistantStreamWritesAReplyStoredJustBeforeTheEnd(t *testing.T) {
	for _, before := range []int{0, 2} {
		srv, s, ss := assistantFinalBetweenReads(t, before)
		w := httptest.NewRecorder()
		st := assistantStreamState{rc: http.NewResponseController(w)}
		hold := make(chan time.Time)
		close(hold) // the step returns at its wait, after what it read is written
		srv.assistantStreamStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, &st, hold, nil)
		if got := w.Body.String(); !strings.Contains(got, "the final reply") || st.after != int64(before+1) {
			t.Errorf("%d earlier: the stream wrote %q up to %d, want the final reply", before, got, st.after)
		}
	}
}

// assistantRetainedReader seeds a live session whose events include a tool result and a proposal, which an erasure
// keeps, and returns the erasure of its person.
func assistantRetainedReader(t *testing.T) (*Server, *assistantFake, types.AssistantSession, func()) {
	t.Helper()
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	s := assistantStartedNoRun(assistantLiveSession("sub-erased-"+uuid.NewString(), nil, bind))
	f.seed(s)
	ctx := context.Background()
	for _, kind := range []string{types.AssistantEventToolResult, types.AssistantEventProposal} {
		if _, err := f.AppendAssistantEvent(ctx, s.ID, kind, []byte(`{"text":"retained"}`)); err != nil {
			t.Fatal(err)
		}
	}
	return srv, f, s, func() {
		if _, _, err := f.EraseAssistantSessionPersonalFields(ctx, []string{s.Principal}); err != nil {
			t.Errorf("erase: %v", err)
		}
	}
}

// The ways an open reader loses its session, each giving the store its steps read: an erasure before a step reads
// the session, an erasure between a step's two reads, and a read of the session that fails. want is what two
// long-poll steps in a row answer.
var assistantReaderLosses = []struct {
	name string
	lose func(f *assistantFake, erase func()) store.AssistantSessionStore
	want [2]int
}{
	{"erased before the reads", func(f *assistantFake, erase func()) store.AssistantSessionStore { erase(); return f }, [2]int{http.StatusNotFound, http.StatusNotFound}},
	{"erased between the reads", func(f *assistantFake, erase func()) store.AssistantSessionStore {
		return &betweenReads{AssistantSessionStore: f, between: erase}
	}, [2]int{http.StatusOK, http.StatusNotFound}},
	{"the session read fails", func(f *assistantFake, _ func()) store.AssistantSessionStore {
		f.sessReadErr = errors.New("store down")
		return f
	}, [2]int{http.StatusInternalServerError, http.StatusInternalServerError}},
}

// An open long-poll whose person loses the session hands them none of the events an erasure keeps: one they no
// longer own is the missing-session refusal, one erased between the reads answers an empty page and then the
// refusal, and a session read that fails answers 500.
func TestAssistantLongPollGivesALostSessionNothing(t *testing.T) {
	for _, c := range assistantReaderLosses {
		srv, f, s, erase := assistantRetainedReader(t)
		ss := c.lose(f, erase)
		now := make(chan time.Time)
		close(now)
		for i, want := range c.want {
			w := httptest.NewRecorder()
			srv.assistantPollStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, 0, now)
			if w.Code != want || strings.Contains(w.Body.String(), "retained") {
				t.Errorf("%s: poll %d = %d %s, want %d and no kept event", c.name, i+1, w.Code, w.Body, want)
			}
			if want == http.StatusNotFound {
				wantReason(t, w, http.StatusNotFound, reasonAssistantSessionNotFound)
			}
		}
	}
}

// An open stream whose person loses the session stops, before it writes any of the events an erasure keeps.
func TestAssistantStreamGivesALostSessionNothing(t *testing.T) {
	for _, c := range assistantReaderLosses {
		srv, f, s, erase := assistantRetainedReader(t)
		ss := c.lose(f, erase)
		w := httptest.NewRecorder()
		st := assistantStreamState{rc: http.NewResponseController(w)}
		hold := make(chan time.Time)
		close(hold)
		for i := 0; i < 2; i++ {
			if srv.assistantStreamStep(w, httptest.NewRequest(http.MethodGet, "/", nil), ss, s, &st, hold, nil) {
				t.Errorf("%s: step %d went on", c.name, i+1)
			}
		}
		if got := w.Body.String(); got != "" || st.after != 0 {
			t.Errorf("%s: the stream wrote %q up to %d, want nothing", c.name, got, st.after)
		}
	}
}
