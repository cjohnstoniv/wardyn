// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A queue left at shutdown is delivered in BatchSize requests, not as one POST
// a collector with a body cap would refuse whole (#2313).
func TestWebhookSink_DrainFlushesBatchSizeAtATime(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sizes = append(sizes, bytes.Count(body, []byte("\n")))
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	w, err := NewWebhookSink(WebhookConfig{URL: srv.URL, BatchSize: 3, FlushInterval: "1h", BufferSize: 16, MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	for range 7 {
		_ = w.Emit(context.Background(), types.AuditEvent{ID: uuid.New(), Action: "drain.test"})
	}
	batch := []types.AuditEvent{}
	w.drainAndFlush(&batch, func(c context.Context) {
		if len(batch) > 0 {
			w.deliverWithRetry(c, batch)
			batch = batch[:0]
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) != 3 || sizes[0] != 3 || sizes[1] != 3 || sizes[2] != 1 {
		t.Fatalf("request sizes = %v, want [3 3 1]", sizes)
	}
}

// A 429's Retry-After is waited out and the batch delivered; a refusal no retry changes is posted once and counted.
func TestWebhookSink_RetryFollowsTheCollectorsAnswer(t *testing.T) {
	for _, tc := range []struct {
		status       int
		retryAfter   string
		posts, drops int64
		wait         time.Duration
	}{
		{http.StatusTooManyRequests, "1", 2, 0, time.Second},
		{http.StatusRequestTimeout, "", 2, 0, 0},
		{http.StatusInternalServerError, "", 2, 0, 0},
		{http.StatusBadRequest, "", 1, 1, 0},
		{http.StatusForbidden, "", 1, 1, 0},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			var posts atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				if posts.Add(1) == 1 {
					rw.Header().Set("Retry-After", tc.retryAfter)
					rw.WriteHeader(tc.status)
				}
			}))
			t.Cleanup(srv.Close)
			w, err := NewWebhookSink(WebhookConfig{URL: srv.URL, RetryBaseDelay: "1ms"})
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			w.deliverWithRetry(t.Context(), []types.AuditEvent{{ID: uuid.New(), Action: "retry.test"}})
			if posts.Load() != tc.posts || w.Drops() != tc.drops {
				t.Errorf("posts = %d, drops = %d; want %d, %d", posts.Load(), w.Drops(), tc.posts, tc.drops)
			}
			if took := time.Since(start); took < tc.wait {
				t.Errorf("delivered after %s, want the Retry-After's %s waited out", took, tc.wait)
			}
		})
	}
}
