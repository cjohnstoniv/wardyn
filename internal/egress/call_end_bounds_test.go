// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"math"
	"testing"
	"time"
)

// TestCallInput: anthropic and bedrock input is the sum, which must fit int64; the others report input as it is.
func TestCallInput(t *testing.T) {
	const max = int64(math.MaxInt64)
	for _, tc := range []struct {
		vendor          string
		in, read, write int64
		want            int64
		ok              bool
	}{
		{"anthropic", 10, 3, 2, 15, true},
		{"bedrock", 10, 3, 2, 15, true},
		{"openai", 10, 3, 2, 10, true},
		{"ollama", 10, 3, 2, 10, true},
		{"anthropic", max, 0, 0, max, true},
		{"anthropic", max - 1, 1, 0, max, true},
		{"anthropic", max - 2, 1, 1, max, true},
		{"anthropic", max, 1, 0, 0, false},
		{"bedrock", max - 1, 1, 1, 0, false},
		{"bedrock", 0, max, 1, 0, false},
		{"anthropic", 0, max, max, 0, false},
		{"openai", max, max, max, max, true},
		{"anthropic", -1, 0, 0, 0, false},
		{"openai", 0, -1, 0, 0, false},
	} {
		got, ok := CallInput(tc.vendor, tc.in, tc.read, tc.write)
		if ok != tc.ok || got != tc.want {
			t.Errorf("CallInput(%s, %d, %d, %d) = %d, %v; want %d, %v", tc.vendor, tc.in, tc.read, tc.write, got, ok, tc.want, tc.ok)
		}
	}
}

// TestCallEndValid_InputSum: a record whose computed input cannot be held is refused, the exact maximum is not.
func TestCallEndValid_InputSum(t *testing.T) {
	const max = int64(math.MaxInt64)
	for _, tc := range []struct {
		vendor          string
		in, read, write int64
		valid           bool
	}{
		{"anthropic", max, 0, 0, true},
		{"anthropic", max - 1, 1, 0, true},
		{"anthropic", max - 1, 1, 1, false},
		{"bedrock", max, 0, 1, false},
		{"openai", max, max, max, true},
	} {
		c := validCall()
		c.Usage.Vendor, c.Usage.Input, c.Usage.CacheRead, c.Usage.CacheWrite = tc.vendor, tc.in, tc.read, tc.write
		if got := c.Valid(callNow); got != tc.valid {
			t.Errorf("%s %d+%d+%d: Valid = %v, want %v", tc.vendor, tc.in, tc.read, tc.write, got, tc.valid)
		}
	}
}

// TestCallEndValid_TimesAtTheEpoch: times from the epoch on are valid, one nanosecond before is not, and no
// retention cutoff applies after it.
func TestCallEndValid_TimesAtTheEpoch(t *testing.T) {
	epoch := time.Unix(0, 0).UTC()
	at := func(start time.Time) *CallEnd {
		c := validCall()
		answered := start.Add(time.Second)
		c.StartedAt, c.SentAt, c.AnsweredAt, c.EndedAt = start, start, &answered, start.Add(2*time.Second)
		return c
	}
	now := epoch.Add(time.Hour)
	for name, tc := range map[string]struct {
		c     *CallEnd
		valid bool
	}{
		"starts at the epoch":        {at(epoch), true},
		"starts a nanosecond before": {at(epoch.Add(-time.Nanosecond)), false},
		"starts a second before":     {at(epoch.Add(-time.Second)), false},
		"ends before the epoch":      {at(epoch.Add(-time.Hour)), false},
		"starts a nanosecond after":  {at(epoch.Add(time.Nanosecond)), true},
	} {
		if got := tc.c.Valid(now); got != tc.valid {
			t.Errorf("%s: Valid = %v, want %v", name, got, tc.valid)
		}
	}
	early := at(epoch.Add(time.Second))
	early.SentAt = epoch.Add(-time.Second) // before start: refused by order, and by the epoch
	if early.Valid(now) {
		t.Error("a send before the epoch was accepted")
	}
	// No cutoff: a call a year after the epoch is valid on a clock a year after it.
	if !at(epoch.Add(365 * 24 * time.Hour)).Valid(epoch.Add(366 * 24 * time.Hour)) {
		t.Error("a call from 1971 was refused")
	}
	last := time.Unix(0, math.MaxInt64).UTC()
	for name, ok := range map[string]bool{"epoch": NanosRepresentable(epoch), "last nanosecond": NanosRepresentable(last)} {
		if !ok {
			t.Errorf("%s is not representable", name)
		}
	}
	for name, tm := range map[string]time.Time{"before": epoch.Add(-time.Nanosecond), "after": last.Add(time.Nanosecond), "zero": {}} {
		if NanosRepresentable(tm) {
			t.Errorf("%s time is representable", name)
		}
	}
}
