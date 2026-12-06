// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

// White-box (package client): the idle bound, the reconnect delay and runEventsOnce are unexported.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fastStreams shrinks the stream timers for one test.
func fastStreams(t *testing.T, idle time.Duration) {
	t.Helper()
	oi, od := streamIdleFor, streamReconnectDelay
	streamIdleFor, streamReconnectDelay = idle, 5*time.Millisecond
	t.Cleanup(func() { streamIdleFor, streamReconnectDelay = oi, od })
}

// sseServer serves h as an event stream: headers and the opener are flushed before h runs, and h gets the
// 1-based connection number and the Last-Event-ID the connection sent.
func sseServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request, n int, last string)) *httptest.Server {
	t.Helper()
	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(conns.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "retry: 1000\n: open\n\n")
		w.(http.Flusher).Flush()
		h(w, r, n, r.Header.Get("Last-Event-ID"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func evLine(id int, typ string) string {
	return fmt.Sprintf("id: %d\nevent: %s\ndata: {\"id\":%d,\"type\":%q,\"state\":\"COMPLETED\"}\n\n", id, typ, id, typ)
}

func followEvents(t *testing.T, srv *httptest.Server, after uint64, fn func(RunEvent) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return New(srv.URL, "tok").RunEvents(ctx, uuid.New(), after, fn)
}

func nilFn(RunEvent) error { return nil }

func wantStall(t *testing.T, err error, cursor string) {
	t.Helper()
	var se *StreamStalledError
	if !errors.As(err, &se) || !errors.Is(err, ErrStreamStalled) || se.Cursor != cursor {
		t.Fatalf("err = %v, want *StreamStalledError at cursor %q", err, cursor)
	}
}

func TestRunEvents_IdleCutReconnectsWithLastAcceptedID(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	var mu sync.Mutex
	var lasts []string
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		mu.Lock()
		lasts = append(lasts, last)
		mu.Unlock()
		if n == 1 {
			fmt.Fprint(w, evLine(4, RunEventReady))
			w.(http.Flusher).Flush()
			<-r.Context().Done() // quiet until the client cuts it
			return
		}
		fmt.Fprint(w, evLine(5, RunEventEnded))
	})
	var ids []uint64
	if err := followEvents(t, srv, 0, func(ev RunEvent) error { ids = append(ids, ev.ID); return nil }); err != nil {
		t.Fatalf("RunEvents: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || ids[0] != 4 || ids[1] != 5 || len(lasts) != 2 || lasts[1] != "4" {
		t.Fatalf("ids = %v, Last-Event-ID per connection = %q, want [4 5] and a resume at 4", ids, lasts)
	}
}

func TestRunEvents_OpenerOnlyStallsCount(t *testing.T) {
	fastStreams(t, 60*time.Millisecond)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) { <-r.Context().Done() })
	wantStall(t, followEvents(t, srv, 7, nilFn), "7")
}

func TestRunEvents_CommentFloodStalls(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		for r.Context().Err() == nil {
			if _, err := fmt.Fprint(w, ": open\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	})
	start := time.Now()
	wantStall(t, followEvents(t, srv, 0, nilFn), "0")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the flood held the idle cut off for %s", d)
	}
}

func TestRunEvents_PartialEventDoesNotResetIdle(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	var accepted atomic.Int32
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		for r.Context().Err() == nil {
			if _, err := fmt.Fprint(w, "data: {\"id\":1,\"type\":\"ready\"}\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	})
	wantStall(t, followEvents(t, srv, 0, func(RunEvent) error { accepted.Add(1); return nil }), "0")
	if accepted.Load() != 0 {
		t.Fatalf("an event with no blank line was dispatched %d times", accepted.Load())
	}
}

func TestRunEvents_OpenerOnlyCloseLoopStalls(t *testing.T) {
	fastStreams(t, time.Minute)
	var conns atomic.Int32
	srv := sseServer(t, func(http.ResponseWriter, *http.Request, int, string) { conns.Add(1) })
	wantStall(t, followEvents(t, srv, 0, nilFn), "0")
	if conns.Load() != streamStallLimit {
		t.Fatalf("%d connections, want %d", conns.Load(), streamStallLimit)
	}
}

func TestRunEvents_ProgressResetsCount(t *testing.T) {
	fastStreams(t, time.Minute)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		switch n {
		case 3:
			fmt.Fprint(w, evLine(1, RunEventReady))
		case 6:
			fmt.Fprint(w, evLine(2, RunEventEnded))
		}
	})
	if err := followEvents(t, srv, 0, nilFn); err != nil {
		t.Fatalf("RunEvents: %v", err)
	}
}

func TestRunEvents_KeepalivesKeepAnIdleRunHealthy(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		for i := 0; i < 34; i++ {
			fmt.Fprint(w, ": keepalive\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(30 * time.Millisecond)
		}
		fmt.Fprint(w, evLine(1, RunEventEnded))
	})
	var ended bool
	if err := followEvents(t, srv, 0, func(ev RunEvent) error { ended = ev.Type == RunEventEnded; return nil }); err != nil || !ended {
		t.Fatalf("err = %v, ended = %v, want a healthy idle run to reach ended", err, ended)
	}
}

func TestRunEvents_CancelWhileIdleReturnsPromptly(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) { <-r.Context().Done() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(srv.URL, "tok").RunEvents(ctx, uuid.New(), 0, nilFn) }()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || time.Since(start) > 100*time.Millisecond {
			t.Fatalf("err = %v after %s, want context.Canceled within 100ms", err, time.Since(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunEvents did not return after cancel")
	}
}

func TestRunEvents_FnErrorDoesNotAdvanceCursor(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		fmt.Fprint(w, evLine(9, RunEventReady))
	})
	boom := errors.New("boom")
	after := uint64(3)
	c := New(srv.URL, "tok")
	_, _, err := c.runEventsOnce(context.Background(), uuid.New(), &after, func(RunEvent) error { return boom })
	if !errors.Is(err, boom) || after != 3 {
		t.Fatalf("err = %v, after = %d, want fn's error with the cursor still 3", err, after)
	}
}

// A handler that outlasts the idle bound does not cut the stream: the cut waits while the handler runs, and a
// healthy connection is not reconnected for a slow sink.
func TestRunEvents_SlowHandlerDoesNotCutAHealthyStream(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	var conns atomic.Int32
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		conns.Add(1)
		fmt.Fprint(w, evLine(4, RunEventReady))
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, evLine(5, RunEventEnded))
	})
	var ids []uint64
	err := followEvents(t, srv, 0, func(ev RunEvent) error {
		if ev.ID == 4 {
			time.Sleep(350 * time.Millisecond) // three idle bounds inside the handler
		}
		ids = append(ids, ev.ID)
		return nil
	})
	if err != nil {
		t.Fatalf("RunEvents: %v", err)
	}
	if len(ids) != 2 || ids[0] != 4 || ids[1] != 5 || conns.Load() != 1 {
		t.Fatalf("ids = %v over %d connections, want [4 5] over one", ids, conns.Load())
	}
}

// A silent peer is still cut after the handler returns: the pause gives back only what the wait had left.
func TestRunEvents_SilentPeerAfterASlowHandlerStillStalls(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		if n == 1 {
			fmt.Fprint(w, evLine(4, RunEventReady))
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	})
	wantStall(t, followEvents(t, srv, 0, func(ev RunEvent) error {
		time.Sleep(250 * time.Millisecond)
		return nil
	}), "4")
}

// A frame the handler accepts with none of the idle wait left restarts the cut for a full interval, not for the old
// remainder: resuming the remainder first would leave a timer due at once to close a healthy body before the frame
// counts. That window is a race between the timer's goroutine and the next statement, so many rounds; a revert fails
// this only by losing the race, and pins the end state (body open, cut not fired, frame counted) every time.
func TestReadFrames_AcceptedFrameWithNoTimeLeftIsNotCut(t *testing.T) {
	for round := range 100 {
		body := &closeCounter{}
		pd := newProgressDeadline(body, time.Hour)
		pd.due = time.Now().Add(-time.Second) // nothing left of the wait when the handler is entered
		sc := bufio.NewScanner(strings.NewReader("event: ready\ndata: {}\n\n"))
		_, progressed, err := readFrames(sc, pd, func(sseFrame) (bool, bool, error) { return false, true, nil })
		time.Sleep(time.Millisecond) // a timer left due at once would have fired by now
		pd.stop()
		if err != nil || !progressed || pd.fired() || body.n.Load() != 0 {
			t.Fatalf("round %d: err %v, progressed %v, fired %v, closed %d times; want an accepted frame counted and the body open", round, err, progressed, pd.fired(), body.n.Load())
		}
	}
}

type closeCounter struct{ n atomic.Int32 }

func (c *closeCounter) Close() error { c.n.Add(1); return nil }
