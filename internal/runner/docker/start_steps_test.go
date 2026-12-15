// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"log/slog"
	"slices"
	"testing"
	"time"
)

// stepClock advances 10ms on every read, so each step's elapsed time is deterministic.
func stepClock() func() time.Time {
	t := time.Unix(0, 0)
	return func() time.Time {
		t = t.Add(10 * time.Millisecond)
		return t
	}
}

func timedSteps() *startSteps {
	s := &startSteps{now: stepClock(), open: -1}
	s.begin = s.now()
	return s
}

func attrMap(t *testing.T, attrs []any) (keys []string, vals map[string]slog.Value) {
	t.Helper()
	vals = map[string]slog.Value{}
	for _, a := range attrs {
		at, ok := a.(slog.Attr)
		if !ok {
			t.Fatalf("attr %v is not a slog.Attr", a)
		}
		keys = append(keys, at.Key)
		vals[at.Key] = at.Value
	}
	return keys, vals
}

func TestStartStepsRecordsEveryStepInOrder(t *testing.T) {
	s := timedSteps()
	names := []string{"image_check", "arch_check", "proxy_image", "network", "proxy_start", "seed", "dns_seed", "agent_create", "agent_start"}
	for _, n := range names {
		s.step(n)()
	}
	keys, vals := attrMap(t, s.attrs())
	want := []string{}
	for _, n := range names {
		want = append(want, n+"_ms")
	}
	want = append(want, "total_ms")
	if !slices.Equal(keys, want) {
		t.Fatalf("attr keys = %v, want %v", keys, want)
	}
	for _, n := range names {
		if got := vals[n+"_ms"].Int64(); got != 10 {
			t.Errorf("%s_ms = %d, want 10", n, got)
		}
	}
	if s.failed() != "" {
		t.Errorf("failed = %q, want none", s.failed())
	}
}

func TestStartStepsNamesTheStepLeftOpen(t *testing.T) {
	s := timedSteps()
	s.step("network")()
	s.step("proxy_start") // returned an error: done never ran
	if got := s.failed(); got != "proxy_start" {
		t.Fatalf("failed = %q, want proxy_start", got)
	}
	keys, vals := attrMap(t, s.attrs())
	if !slices.Equal(keys, []string{"network_ms", "proxy_start_ms", "total_ms", "failed_step"}) {
		t.Fatalf("attr keys = %v", keys)
	}
	if got := vals["failed_step"].String(); got != "proxy_start" {
		t.Errorf("failed_step = %q, want proxy_start", got)
	}
	if got := vals["proxy_start_ms"].Int64(); got <= 0 {
		t.Errorf("an open step must still report its time so far, got %d", got)
	}
}

func TestStartStepsDoneTwiceKeepsFirstElapsed(t *testing.T) {
	s := timedSteps()
	done := s.step("seed")
	done()
	done()
	if got := s.steps[0].elapsed; got != 10*time.Millisecond {
		t.Fatalf("elapsed = %v, want 10ms", got)
	}
}

func TestStartStepsNilReceiverIsSafe(t *testing.T) {
	var s *startSteps
	s.step("network")()
	if s.failed() != "" || s.attrs() != nil {
		t.Fatal("a nil startSteps must record nothing")
	}
	s.log("create", "run")
}
