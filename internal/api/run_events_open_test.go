// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRunEvents_OpensWithCommentAndNoCacheHeaders: the stream's first bytes are the retry line and the
// opening comment, and its headers tell an intermediary not to cache, transform or buffer it.
func TestRunEvents_OpensWithCommentAndNoCacheHeaders(t *testing.T) {
	srv, _, run := statusDetailDispatchFixture(t, &fakeRunner{})
	dispatchOnce(srv, run)
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/runs/"+run.ID.String()+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for k, want := range map[string]string{
		"Content-Type":      "text/event-stream",
		"Cache-Control":     "no-cache, no-transform",
		"X-Accel-Buffering": "no",
	} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	sc := bufio.NewScanner(resp.Body)
	for _, want := range []string{"retry: 1000", ": open", ""} {
		if !sc.Scan() || sc.Text() != want {
			t.Fatalf("opening line = %q (err %v), want %q", sc.Text(), sc.Err(), want)
		}
	}
}
