// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
)

// stampedCollector answers each request with status(n) and, when retryAfter is
// set, that Retry-After; it notes when each request arrived.
func stampedCollector(t *testing.T, status func(n int) int, retryAfter func() string) (url string, arrivals func() []time.Time) {
	t.Helper()
	var mu sync.Mutex
	var at []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		at = append(at, time.Now())
		n := len(at)
		mu.Unlock()
		if retryAfter != nil {
			w.Header().Set("Retry-After", retryAfter())
		}
		w.WriteHeader(status(n))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), at...)
	}
}

// Every status outside the OTLP retryable list is final: one request, then the
// batch is counted as dropped, whatever MaxRetries allows.
func TestOTLPSink_PermanentStatusIsNotRetried(t *testing.T) {
	t.Parallel()
	for _, code := range []int{400, 401, 403, 404, 413, 415, 422, 500, 501} {
		url, arrivals := stampedCollector(t, func(int) int { return code }, nil)
		sink, cancel, done := startOTLP(t, sinks.OTLPConfig{
			Endpoint: url, BatchSize: 2, FlushInterval: "1h", MaxRetries: 3, RetryBaseDelay: "1ms",
		})
		_ = sink.Emit(context.Background(), makeEvent("permanent.a"))
		_ = sink.Emit(context.Background(), makeEvent("permanent.b"))
		waitThenSettle(t, 60*time.Millisecond, func() bool { return sink.Drops() != 0 })
		cancel()
		<-done
		if got := len(arrivals()); got != 1 {
			t.Errorf("status %d: %d requests, want 1 (a permanent refusal is not retried)", code, got)
		}
		if got := sink.Drops(); got != 2 {
			t.Errorf("status %d: drops = %d, want 2 (the whole batch)", code, got)
		}
	}
}

// 408, 429, 502, 503 and 504 are retried and the batch lands when the collector recovers.
func TestOTLPSink_RetryableStatusesAreRetried(t *testing.T) {
	t.Parallel()
	for _, code := range []int{408, 429, 502, 503, 504} {
		url, arrivals := stampedCollector(t, func(n int) int {
			if n < 2 {
				return code
			}
			return http.StatusOK
		}, nil)
		sink, cancel, done := startOTLP(t, sinks.OTLPConfig{
			Endpoint: url, BatchSize: 1, FlushInterval: "1h", MaxRetries: 3, RetryBaseDelay: "1ms",
		})
		_ = sink.Emit(context.Background(), makeEvent("retryable"))
		waitThenSettle(t, 60*time.Millisecond, func() bool { return len(arrivals()) >= 2 })
		cancel()
		<-done
		if got := len(arrivals()); got != 2 {
			t.Errorf("status %d: %d requests, want 2", code, got)
		}
		if got := sink.Drops(); got != 0 {
			t.Errorf("status %d: drops = %d after a retry that landed, want 0", code, got)
		}
	}
}

// Backpressure: a 429 with Retry-After holds the next attempt back at least that
// long, past the sink's own 1 ms backoff, and an HTTP date reads the same way.
func TestOTLPSink_RetryAfterDelaysTheNextAttempt(t *testing.T) {
	t.Parallel()
	for name, header := range map[string]func() string{
		"seconds":   func() string { return "1" },
		"HTTP date": func() string { return time.Now().Add(2 * time.Second).UTC().Format(http.TimeFormat) },
	} {
		url, arrivals := stampedCollector(t, func(n int) int {
			if n < 2 {
				return http.StatusTooManyRequests
			}
			return http.StatusOK
		}, header)
		sink, cancel, done := startOTLP(t, sinks.OTLPConfig{
			Endpoint: url, BatchSize: 1, FlushInterval: "1h", MaxRetries: 3, RetryBaseDelay: "1ms",
		})
		_ = sink.Emit(context.Background(), makeEvent("backpressure"))
		deadline := time.Now().Add(6 * time.Second)
		for len(arrivals()) < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		// The collector stamps an arrival before it answers, so let the 200 reach the
		// sink: cancelling first fails the in-flight attempt and counts it as a drop.
		time.Sleep(200 * time.Millisecond)
		cancel()
		<-done
		at := arrivals()
		if len(at) != 2 {
			t.Fatalf("%s: %d requests, want 2", name, len(at))
		}
		// An HTTP date has whole-second resolution, so allow a second of rounding.
		if gap := at[1].Sub(at[0]); gap < 900*time.Millisecond {
			t.Errorf("%s: second attempt after %v, want at least the Retry-After", name, gap)
		}
		if sink.Drops() != 0 {
			t.Errorf("%s: drops = %d, want 0", name, sink.Drops())
		}
	}
}
