// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"log/slog"
	"time"
)

// startSteps times the steps of one sandbox bring-up so the slow ones can be told apart: a step is
// timed from step to the done func it returns, and the whole record is logged once at the end
// (log). It is not safe for concurrent use: one bring-up runs its steps in sequence. A nil
// *startSteps times nothing, so a caller outside a bring-up passes nil.
type startSteps struct {
	now   func() time.Time
	begin time.Time
	steps []startStep
	open  int // index in steps of the step started but not finished, or -1
}

// startStep is one timed step; elapsed is set when its done func runs, or when the record is read
// for a step that never finished.
type startStep struct {
	name    string
	started time.Time
	elapsed time.Duration
	done    bool
}

func newStartSteps() *startSteps {
	return &startSteps{now: time.Now, begin: time.Now(), open: -1}
}

// step starts timing the step name and returns the func that stops it. A step whose done func is
// never called (the caller returned an error first) stays open, and log names it as the step that
// failed; so call done only after the step's error check.
func (s *startSteps) step(name string) func() {
	if s == nil {
		return func() {}
	}
	s.steps = append(s.steps, startStep{name: name, started: s.now()})
	i := len(s.steps) - 1
	s.open = i
	return func() {
		st := &s.steps[i]
		if st.done {
			return
		}
		st.elapsed, st.done = s.now().Sub(st.started), true
		if s.open == i {
			s.open = -1
		}
	}
}

// failed is the name of the step still open, or "" when none is.
func (s *startSteps) failed() string {
	if s == nil || s.open < 0 {
		return ""
	}
	return s.steps[s.open].name
}

// attrs is the record as slog attributes: one <name>_ms per step in the order they ran (an open
// step counts up to now), total_ms, and failed_step when a step never finished.
func (s *startSteps) attrs() []any {
	if s == nil {
		return nil
	}
	end := s.now()
	out := make([]any, 0, len(s.steps)+2)
	for _, st := range s.steps {
		el := st.elapsed
		if !st.done {
			el = end.Sub(st.started)
		}
		out = append(out, slog.Int64(st.name+"_ms", el.Milliseconds()))
	}
	out = append(out, slog.Int64("total_ms", end.Sub(s.begin).Milliseconds()))
	if f := s.failed(); f != "" {
		out = append(out, slog.String("failed_step", f))
	}
	return out
}

// log writes the one "sandbox start steps" line for run runID: op is "create" or "start".
func (s *startSteps) log(op, runID string) {
	if s == nil {
		return
	}
	slog.Info("sandbox start steps", append([]any{slog.String("op", op), slog.String("run_id", runID)}, s.attrs()...)...)
}
