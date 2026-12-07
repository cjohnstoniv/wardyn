// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package retryafter

import (
	"math"
	"net/http"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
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
		{"future HTTP date", now.Add(28 * time.Minute).Format(http.TimeFormat), 28 * time.Minute},
		{"past HTTP date", now.Add(-time.Hour).Format(http.TimeFormat), 0},
		{"date at now", now.Format(http.TimeFormat), 0},
		{"garbage", "soon", 0},
		{"fractional seconds", "1.5", 0},
	} {
		if got := Parse(tc.in, now); got != tc.want {
			t.Errorf("%s: Parse(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}
