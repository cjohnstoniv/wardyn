// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package retryafter reads a Retry-After header, the one parser for the callers that
// accept both of its forms: a number of seconds or an HTTP date.
package retryafter

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Parse is the wait h asks for, measured from now. A whole number of seconds is that
// long, saturating instead of overflowing; an HTTP date is the time from now until it,
// and a date that has passed is zero. An empty, negative or unreadable value is zero,
// which leaves the caller on its own backoff schedule.
func Parse(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if secs, err := strconv.ParseInt(h, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > int64(math.MaxInt64/time.Second) {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}
