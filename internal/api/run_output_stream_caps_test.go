// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A reader that opens with no cursor after the tail's front was trimmed is sent no gap: its first line simply starts
// at the first byte kept, and the end is not complete, because the stream did not deliver the bytes before it.
func TestRunOutputStream_TrimmedFrontSendsNoGap(t *testing.T) {
	m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputTailBytes, c.RunOutputPersistOff = 16, true })
	ts := m.serve(t)
	line := strings.Repeat("a", 10) + "\n"
	m.write(line, line, line, line) // 44 bytes through a ring that keeps 16: the front kept is offset 28
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	frames := []outFrame{mustNext(t, c), mustNext(t, c)}
	if ok, err := m.srv.casRunState(t.Context(), m.id, types.RunRunning, types.RunCompleted); !ok || err != nil {
		t.Fatalf("end the run: %v %v", ok, err)
	}
	m.srv.finishRunOutput(t.Context(), m.id)
	frames = append(frames, c.drain()...)
	for _, f := range frames {
		if f.event == "gap" {
			t.Fatalf("frames = %+v, want no gap for a trimmed front", frames)
		}
	}
	if len(frames) != 3 {
		t.Fatalf("frames = %+v, want two lines and an end", frames)
	}
	if d := frames[0].line(t); d.Offset != 28 || d.Text != "aaaa\n" {
		t.Fatalf("first line = %+v, want the kept front at offset 28", d)
	}
	if d := frames[1].line(t); d.Offset != 33 || d.Text != line {
		t.Fatalf("second line = %+v, want the next line at offset 33", d)
	}
	if end := frames[2].end(t); end.Complete || !strings.HasSuffix(end.Cursor, ":44") {
		t.Fatalf("end = %+v, want complete false at offset 44: bytes [0,28) were never delivered", end)
	}
}

// streamsOpen is how many event or output streams the server holds, whoever opened them.
func streamsOpen(srv *Server) int {
	srv.runEvents.mu.Lock()
	defer srv.runEvents.mu.Unlock()
	n := 0
	for _, c := range srv.runEvents.streams {
		n += c
	}
	return n
}

// openEventsAsCookie opens GET /runs/{id}/events as cookie and returns the status; the stream is held until ctx ends.
func openEventsAsCookie(t *testing.T, ctx context.Context, base string, id uuid.UUID, cookie *http.Cookie) (int, errorBody) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/runs/"+id.String()+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	var body errorBody
	if resp.StatusCode != http.StatusOK {
		_ = json.NewDecoder(resp.Body).Decode(&body)
	}
	return resp.StatusCode, body
}

// The output stream takes its slot from the event stream's cap: a principal's events and output streams together
// are at most maxRunEventStreams, and past it either route answers 422 event_stream_cap.
func TestRunOutputStream_SharesEventStreamCap(t *testing.T) {
	m := newMemStream(t, types.RunRunning)
	m.srv.runEvents.hold = 0 // hold the streams open
	ts := m.serve(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for i := range maxRunEventStreams {
		if i%2 == 0 {
			if code, _ := openEventsAsCookie(t, ctx, ts.URL, m.id, m.cookie); code != http.StatusOK {
				t.Fatalf("events stream %d: status %d", i, code)
			}
			continue
		}
		if _, code := openOutputStream(t, ctx, ts.URL, m.id, m.cookie, "", ""); code != http.StatusOK {
			t.Fatalf("output stream %d: status %d", i, code)
		}
	}
	over, code := openOutputStream(t, ctx, ts.URL, m.id, m.cookie, "", "")
	var body errorBody
	_ = json.NewDecoder(over.resp.Body).Decode(&body)
	if code != http.StatusUnprocessableEntity || body.Reason != string(authz.ReasonEventStreamCap) {
		t.Fatalf("output stream %d: status %d reason %q, want 422 event_stream_cap", maxRunEventStreams+1, code, body.Reason)
	}
	if code, body := openEventsAsCookie(t, ctx, ts.URL, m.id, m.cookie); code != http.StatusUnprocessableEntity || body.Reason != string(authz.ReasonEventStreamCap) {
		t.Fatalf("events stream %d: status %d reason %q, want 422 event_stream_cap", maxRunEventStreams+1, code, body.Reason)
	}
}

// Every way a stream can end gives its slot back: after each, the principal opens the full cap again.
func TestRunOutputStream_SlotReleasedOnEveryExit(t *testing.T) {
	// reopensFull opens the cap's worth of streams, then lets them all go and waits for the slots.
	reopensFull := func(t *testing.T, m *memStream, ts *httptest.Server) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		for i := range maxRunEventStreams {
			if _, code := openOutputStream(t, ctx, ts.URL, m.id, m.cookie, "", ""); code != http.StatusOK {
				cancel()
				t.Fatalf("stream %d after the exit: status %d, want 200", i+1, code)
			}
		}
		cancel()
		waitFor(t, "the slots to be given back", func() bool { return streamsOpen(m.srv) == 0 })
	}
	exits := map[string]func(t *testing.T) (*memStream, *httptest.Server, func()){
		"client gone": func(t *testing.T) (*memStream, *httptest.Server, func()) {
			m := newMemStream(t, types.RunRunning)
			m.srv.runEvents.hold = 0
			ts := m.serve(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			m.open(t, ctx, ts, "")
			waitFor(t, "the stream to take its slot", func() bool { return streamsOpen(m.srv) == 1 })
			return m, ts, cancel
		},
		"hold": func(t *testing.T) (*memStream, *httptest.Server, func()) {
			m := newMemStream(t, types.RunRunning)
			m.srv.runEvents.hold = 150 * time.Millisecond
			ts := m.serve(t)
			m.open(t, shortCtx(t, 10*time.Second), ts, "")
			return m, ts, func() {}
		},
		"end": func(t *testing.T) (*memStream, *httptest.Server, func()) {
			m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputPersistOff = true })
			m.srv.runEvents.hold = 0
			m.write("done\n")
			if ok, err := m.srv.casRunState(t.Context(), m.id, types.RunRunning, types.RunCompleted); !ok || err != nil {
				t.Fatalf("end the run: %v %v", ok, err)
			}
			m.srv.finishRunOutput(t.Context(), m.id)
			ts := m.serve(t)
			m.open(t, shortCtx(t, 10*time.Second), ts, "")
			return m, ts, func() {}
		},
		"fence cut": func(t *testing.T) (*memStream, *httptest.Server, func()) {
			revs := &flippableRevocations{}
			m := newMemStream(t, types.RunRunning, func(c *Config) { c.SessionRevocations = revs })
			m.srv.runEvents.hold = 0
			ts := m.serve(t)
			m.open(t, shortCtx(t, 10*time.Second), ts, "")
			waitFor(t, "the stream to take its slot", func() bool { return streamsOpen(m.srv) == 1 })
			revs.revoked.Store(true)
			return m, ts, func() {
				waitFor(t, "the cut", func() bool { return streamsOpen(m.srv) == 0 })
				revs.revoked.Store(false)
			}
		},
	}
	for name, setup := range exits {
		t.Run(name, func(t *testing.T) {
			m, ts, exit := setup(t)
			exit()
			waitFor(t, "the slot to be given back", func() bool { return streamsOpen(m.srv) == 0 })
			reopensFull(t, m, ts)
		})
	}
}
