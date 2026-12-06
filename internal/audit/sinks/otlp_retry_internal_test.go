// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestOTLPRetryWait(t *testing.T) {
	t.Parallel()
	base := 200 * time.Millisecond
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"no answer keeps the backoff", errors.New("http post: dial refused"), base},
		{"status without Retry-After keeps the backoff", &otlpStatusError{status: 503}, base},
		{"Retry-After longer than the backoff wins", &otlpStatusError{status: 429, retryAfter: 5 * time.Second}, 5 * time.Second},
		{"Retry-After shorter than the backoff loses", &otlpStatusError{status: 429, retryAfter: time.Millisecond}, base},
		{"a long Retry-After is capped", &otlpStatusError{status: 503, retryAfter: time.Hour}, maxOTLPRetryAfter},
	} {
		if got := otlpRetryWait(base, tc.err, 0); got != tc.want {
			t.Errorf("%s: wait = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Jitter only stretches the backoff, by at most otlpJitter, and never shortens a Retry-After.
func TestOTLPRetryWaitJitter(t *testing.T) {
	t.Parallel()
	base := 200 * time.Millisecond
	conn := errors.New("http post: connection refused")
	for _, tc := range []struct {
		r    float64
		want time.Duration
	}{{0, base}, {0.5, 225 * time.Millisecond}, {0.999999, 250*time.Millisecond - 1}} {
		got := otlpRetryWait(base, conn, tc.r)
		if tc.r > 0.9 {
			if got < 249*time.Millisecond || got >= 250*time.Millisecond {
				t.Errorf("r=%v: wait = %v, want just under 250ms", tc.r, got)
			}
		} else if got != tc.want {
			t.Errorf("r=%v: wait = %v, want %v", tc.r, got, tc.want)
		}
	}
	// A Retry-After above the jittered backoff is waited exactly, whatever the jitter.
	se := &otlpStatusError{status: 429, retryAfter: 5 * time.Second}
	for _, r := range []float64{0, 0.5, 0.999} {
		if got := otlpRetryWait(base, se, r); got != 5*time.Second {
			t.Errorf("r=%v: wait = %v, want 5s", r, got)
		}
	}
}

func TestOTLPStatusErrorRetryable(t *testing.T) {
	t.Parallel()
	want := map[int]bool{
		http.StatusRequestTimeout: true, http.StatusTooManyRequests: true, http.StatusBadGateway: true,
		http.StatusServiceUnavailable: true, http.StatusGatewayTimeout: true,
		http.StatusBadRequest: false, http.StatusUnauthorized: false, http.StatusForbidden: false,
		http.StatusNotFound: false, http.StatusRequestEntityTooLarge: false,
		http.StatusInternalServerError: false, http.StatusNotImplemented: false,
		http.StatusMovedPermanently: false,
	}
	for code, w := range want {
		if got := (&otlpStatusError{status: code}).retryable(); got != w {
			t.Errorf("status %d: retryable = %v, want %v", code, got, w)
		}
	}
}
