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
		if got := otlpRetryWait(base, tc.err); got != tc.want {
			t.Errorf("%s: wait = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOTLPStatusErrorRetryable(t *testing.T) {
	t.Parallel()
	want := map[int]bool{
		http.StatusTooManyRequests: true, http.StatusBadGateway: true,
		http.StatusServiceUnavailable: true, http.StatusGatewayTimeout: true,
		http.StatusBadRequest: false, http.StatusUnauthorized: false, http.StatusForbidden: false,
		http.StatusNotFound: false, http.StatusRequestTimeout: false, http.StatusRequestEntityTooLarge: false,
		http.StatusInternalServerError: false, http.StatusNotImplemented: false,
		http.StatusMovedPermanently: false,
	}
	for code, w := range want {
		if got := (&otlpStatusError{status: code}).retryable(); got != w {
			t.Errorf("status %d: retryable = %v, want %v", code, got, w)
		}
	}
}
