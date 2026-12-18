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

// halt stops the clock of the step still open, keeping it open so it is still the one named as
// failed. A caller whose step failed calls it before the compensation that follows (a rollback, a
// proxy removal), so that work is not counted in the failed step's time.
func (s *startSteps) halt() {
	if s == nil || s.open < 0 {
		return
	}
	if st := &s.steps[s.open]; !st.done {
		st.elapsed, st.done = s.now().Sub(st.started), true
	}
}

// failed is the name of the step that failed given the bring-up's final err: the step still open or,
// when err is set with none open, the stretch the error came from: "setup" before the first step,
// otherwise "after_<the last step that finished>". It is "" when err is nil and no step is open.
func (s *startSteps) failed(err error) string {
	if s == nil {
		return ""
	}
	if s.open >= 0 {
		return s.steps[s.open].name
	}
	if err == nil {
		return ""
	}
	if len(s.steps) == 0 {
		return "setup"
	}
	return "after_" + s.steps[len(s.steps)-1].name
}

// attrs is the record as slog attributes: one <name>_ms per step in the order they ran (an open
// step counts up to now unless halt stopped it), total_ms, and failed_step when the bring-up ended
// in err or a step never finished.
func (s *startSteps) attrs(err error) []any {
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
	if f := s.failed(err); f != "" {
		out = append(out, slog.String("failed_step", f))
	}
	return out
}

// log writes the one "sandbox start steps" line for run runID: op is "create" or "start", and err
// is the error the bring-up returned, nil when it succeeded.
func (s *startSteps) log(op, runID string, err error) {
	if s == nil {
		return
	}
	slog.Info("sandbox start steps", append([]any{slog.String("op", op), slog.String("run_id", runID)}, s.attrs(err)...)...)
}
