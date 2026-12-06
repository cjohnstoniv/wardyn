// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package retryafter

import (
	"math"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.October, 21, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty", "", 0},
		{"seconds", "30", 30 * time.Second},
		{"seconds with spaces", " 7 ", 7 * time.Second},
		{"zero", "0", 0},
		{"negative", "-5", 0},
		{"huge saturates", "99999999999999999", time.Duration(math.MaxInt64)},
		{"too large for int64", "99999999999999999999", 0},
		{"future HTTP date", "Wed, 21 Oct 2026 07:28:00 GMT", 28 * time.Minute},
		{"past HTTP date", "Wed, 21 Oct 2026 06:00:00 GMT", 0},
		{"date at now", "Wed, 21 Oct 2026 07:00:00 GMT", 0},
		{"garbage", "soon", 0},
		{"fractional seconds", "1.5", 0},
	} {
		if got := Parse(tc.in, now); got != tc.want {
			t.Errorf("%s: Parse(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}
