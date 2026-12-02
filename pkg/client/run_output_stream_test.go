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
// the last cursor fn accepted, every line reaches fn once, and the end event is returned.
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
	if err != nil || !end.Complete || end.Cursor != "2:19" || end.State != RunCompleted {
		t.Fatalf("end = %+v, err = %v", end, err)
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
