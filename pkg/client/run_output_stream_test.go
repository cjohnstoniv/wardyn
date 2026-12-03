// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func outLine(gen, off int64, text string) string {
	return fmt.Sprintf("id: %d:%d\nevent: output\ndata: {\"offset\":%d,\"text\":%q}\n\n", gen, off+int64(len(text)), off, text)
}

// TestRunOutputStream_ReconnectsAndReturnsEnd: the server closes a held stream mid-run; the SDK reconnects with
// the last cursor fn accepted, every line reaches fn once, and the end event is returned. The first connection
// delivered a gap, so the end is not complete though the resumed server's end says it is.
func TestRunOutputStream_ReconnectsAndReturnsEnd(t *testing.T) {
	fastStreams(t, time.Minute)
	var mu sync.Mutex
	var lasts []string
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		mu.Lock()
		lasts = append(lasts, last)
		mu.Unlock()
		if n == 1 {
			fmt.Fprint(w, outLine(2, 0, "one\n"), "event: gap\ndata: {\"from\":4,\"to\":9,\"reason\":\"dropped\"}\n\n", outLine(2, 9, "two\n"))
			return // closed before the end
		}
		fmt.Fprint(w, outLine(2, 13, "three\n"),
			"id: 2:19\nevent: end\ndata: {\"state\":\"COMPLETED\",\"cursor\":\"2:19\",\"complete\":true}\n\n")
	})
	var got []RunOutputEvent
	end, err := New(srv.URL, "tok").RunOutputStream(context.Background(), uuid.New(), "", func(ev RunOutputEvent) error {
		got = append(got, ev)
		return nil
	})
	if err != nil || end.Complete || end.Cursor != "2:19" || end.State != RunCompleted {
		t.Fatalf("end = %+v, err = %v; want complete false after the first connection's gap", end, err)
	}
	if len(got) != 4 || got[0].Text != "one\n" || got[0].Cursor != "2:4" || got[1].Type != RunOutputGap ||
		got[1].Reason != RunOutputGapDropped || got[1].From != 4 || got[1].To != 9 || got[3].Text != "three\n" {
		t.Fatalf("events = %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lasts) != 2 || lasts[0] != "" || lasts[1] != "2:13" {
		t.Fatalf("Last-Event-ID per connection = %q, want [\"\" \"2:13\"]", lasts)
	}
}

// TestRunOutputStream_CompleteAcrossReconnects: the end is complete only when every connection of the call was:
// a clean resume keeps the server's complete end, and a trimmed front on the first connection (no gap event, a first
// line past offset 0) downgrades the resumed server's complete end.
func TestRunOutputStream_CompleteAcrossReconnects(t *testing.T) {
	fastStreams(t, time.Minute)
	for _, tc := range []struct {
		name      string
		firstFrom int64
		want      bool
	}{{"clean resume", 0, true}, {"trimmed front", 1800, false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
				if n == 1 {
					fmt.Fprint(w, outLine(2, tc.firstFrom, "one\n"))
					return
				}
				end := tc.firstFrom + 4
				fmt.Fprintf(w, "id: 2:%d\nevent: end\ndata: {\"state\":\"COMPLETED\",\"cursor\":\"2:%d\",\"complete\":true}\n\n", end, end)
			})
			end, err := New(srv.URL, "tok").RunOutputStream(context.Background(), uuid.New(), "", func(RunOutputEvent) error { return nil })
			if err != nil || end.Complete != tc.want {
				t.Fatalf("end = %+v, err = %v; want complete %v", end, err, tc.want)
			}
		})
	}
}

// TestRunOutputStream_StalledRefusalBodyReturnsItsStatus: a refusal whose body arrives in part and then stalls is
// returned with its status once the error-body bound passes, instead of holding the call; a caller's cancellation
// during that read returns the caller's error.
func TestRunOutputStream_StalledRefusalBodyReturnsItsStatus(t *testing.T) {
	old := streamErrBodyFor
	streamErrBodyFor = 100 * time.Millisecond
	t.Cleanup(func() { streamErrBodyFor = old })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"forbid`)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := New(srv.URL, "tok").RunOutputStream(ctx, uuid.New(), "", func(RunOutputEvent) error { return nil })
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s, want the 403 within the error-body bound", err, time.Since(start))
	}
	streamErrBodyFor = time.Minute
	cctx, ccancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, ccancel)
	start = time.Now()
	_, err = New(srv.URL, "tok").RunOutputStream(cctx, uuid.New(), "", func(RunOutputEvent) error { return nil })
	if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s, want the caller's cancellation", err, time.Since(start))
	}
}

// TestStreamClient_DefaultTransportBoundsHeaders: the default client, which sets no whole-request deadline, still
// follows streams through a transport that bounds the wait for response headers; a caller's own transport is kept.
func TestStreamClient_DefaultTransportBoundsHeaders(t *testing.T) {
	tr, ok := New("http://x", "tok").streamClient().Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout <= 0 {
		t.Fatalf("default stream transport = %#v, want a response-header deadline", tr)
	}
	own := &http.Transport{}
	c := New("http://x", "tok")
	c.HTTPClient = &http.Client{Transport: own}
	if got := c.streamClient().Transport; got != own {
		t.Fatalf("caller's transport replaced: %#v", got)
	}
}

// TestRunOutputStream_RefusalIsAPIError: a refusal at opening is returned at once, not retried.
func TestRunOutputStream_RefusalIsAPIError(t *testing.T) {
	var conns int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conns++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"no output is kept for this run","reason":"run_output_not_kept"}`)
	}))
	t.Cleanup(srv.Close)
	_, err := New(srv.URL, "tok").RunOutputStream(context.Background(), uuid.New(), "1:5", func(RunOutputEvent) error { return nil })
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || conns != 1 {
		t.Fatalf("err = %v after %d connections, want one *APIError 409", err, conns)
	}
}

// TestRunOutputStream_UnknownEventsAreNotProgress: complete frames of a type the SDK does not handle are dropped and
// never reset the idle cut, so a server that sends nothing else is a stalled one, with the cursor the last accepted
// line left.
func TestRunOutputStream_UnknownEventsAreNotProgress(t *testing.T) {
	fastStreams(t, 100*time.Millisecond)
	var delivered int
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request, n int, last string) {
		if n == 1 {
			fmt.Fprint(w, outLine(2, 0, "one\n"))
			w.(http.Flusher).Flush()
		}
		for r.Context().Err() == nil {
			if _, err := fmt.Fprint(w, "event: tick\ndata: {}\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := New(srv.URL, "tok").RunOutputStream(ctx, uuid.New(), "", func(RunOutputEvent) error { delivered++; return nil })
	wantStall(t, err, "2:4")
	if delivered != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("delivered %d events in %s, want the one line and a stall within the idle cut", delivered, time.Since(start))
	}
}
