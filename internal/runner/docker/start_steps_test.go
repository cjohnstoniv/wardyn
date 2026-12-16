// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"errors"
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
	keys, vals := attrMap(t, s.attrs(nil))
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
	if s.failed(nil) != "" {
		t.Errorf("failed = %q, want none", s.failed(nil))
	}
}

func TestStartStepsNamesTheStepLeftOpen(t *testing.T) {
	s := timedSteps()
	s.step("network")()
	s.step("proxy_start") // returned an error: done never ran
	if got := s.failed(nil); got != "proxy_start" {
		t.Fatalf("failed = %q, want proxy_start", got)
	}
	keys, vals := attrMap(t, s.attrs(nil))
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
	if s.failed(nil) != "" || s.attrs(nil) != nil {
		t.Fatal("a nil startSteps must record nothing")
	}
	s.log("create", "run", errors.New("boom"))
}

// A failure before the first step (the engine info call, the runtime and spec checks) has no step open
// and none finished: it is named "setup".
func TestStartStepsNamesAFailureBeforeTheFirstStep(t *testing.T) {
	s := timedSteps()
	boom := errors.New("docker: info: refused")
	if got := s.failed(boom); got != "setup" {
		t.Fatalf("failed = %q, want setup", got)
	}
	keys, vals := attrMap(t, s.attrs(boom))
	if !slices.Equal(keys, []string{"total_ms", "failed_step"}) {
		t.Fatalf("attr keys = %v", keys)
	}
	if got := vals["failed_step"].String(); got != "setup" {
		t.Errorf("failed_step = %q, want setup", got)
	}
}

// A failure between two steps (the image volume check after dns_seed, the recording lookup after
// proxy_check) has every step finished: it is named "after_" plus the last step that finished.
func TestStartStepsNamesAFailureBetweenSteps(t *testing.T) {
	s := timedSteps()
	s.step("proxy_check")()
	s.step("network_check")()
	boom := errors.New("docker: inspect agent: refused")
	keys, vals := attrMap(t, s.attrs(boom))
	if !slices.Equal(keys, []string{"proxy_check_ms", "network_check_ms", "total_ms", "failed_step"}) {
		t.Fatalf("attr keys = %v", keys)
	}
	if got := vals["failed_step"].String(); got != "after_network_check" {
		t.Errorf("failed_step = %q, want after_network_check", got)
	}
	if got := s.failed(nil); got != "" {
		t.Errorf("a finished bring-up with no error names no failed step, got %q", got)
	}
}

// A failed step's clock stops at halt: the compensation that runs after it is not in its time, yet the
// step is still the one named as failed.
func TestStartStepsHaltStopsTheFailedStepBeforeCompensation(t *testing.T) {
	var cur time.Time
	s := &startSteps{now: func() time.Time { return cur }, begin: cur, open: -1}
	s.step("agent_create") // the create fails 5ms in
	cur = cur.Add(5 * time.Millisecond)
	s.halt()
	cur = cur.Add(900 * time.Millisecond) // the rollback is slow
	boom := errors.New("docker: create agent: refused")
	_, vals := attrMap(t, s.attrs(boom))
	if got := vals["agent_create_ms"].Int64(); got != 5 {
		t.Errorf("agent_create_ms = %d, want 5 (cleanup excluded)", got)
	}
	if got := vals["total_ms"].Int64(); got != 905 {
		t.Errorf("total_ms = %d, want 905 (cleanup still in the total)", got)
	}
	if got := vals["failed_step"].String(); got != "agent_create" {
		t.Errorf("failed_step = %q, want agent_create", got)
	}
	var nilSteps *startSteps
	nilSteps.halt()
}
