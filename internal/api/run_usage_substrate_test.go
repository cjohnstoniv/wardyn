// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// fnSampler is a usage sampler whose answer is the test's.
type fnSampler struct {
	runner.Runner
	fn func(refs []string) (map[string]runner.SandboxUsage, error)
}

func (f fnSampler) SampleUsage(_ context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	return f.fn(refs)
}

// targetStore is the usage store surface for the tick's reading half: it serves the targets and records the readable
// list each sweep mark was given.
type targetStore struct {
	runUsageStore
	targets []store.RunUsageTarget
	marks   [][]string
}

func (s *targetStore) RunUsageTargets(context.Context, uuid.UUID, int) ([]store.RunUsageTarget, error) {
	return s.targets, nil
}

func (s *targetStore) MarkEndedRunUsageNoReading(_ context.Context, _ uuid.UUID, readable []string) (bool, error) {
	s.marks = append(s.marks, slices.Clone(readable))
	return true, nil
}

func substrateServer(fn func(refs []string) (map[string]runner.SandboxUsage, error)) (*Server, fnSampler) {
	smp := fnSampler{fn: fn}
	return &Server{cfg: Config{Runner: smp, RunnerTarget: "docker"}}, smp
}

// One remote runner that cannot report does not change what a local substrate is known to do: the local run's
// substrate answered with an empty answer, so the sweep marks it, while the unavailable remote is never recorded.
func TestRunUsageSubstrate_MixedRemoteUnavailableStillMarksLocal(t *testing.T) {
	srv, smp := substrateServer(func(refs []string) (map[string]runner.SandboxUsage, error) {
		for _, r := range refs {
			if strings.HasPrefix(r, "runner:") {
				return nil, fmt.Errorf("%w: runner is offline", runner.ErrActivityUnavailable)
			}
		}
		return nil, nil // a supported answer with no reading
	})
	us := &targetStore{targets: []store.RunUsageTarget{
		{ID: uuid.New(), Ref: "local-1", Target: "docker"},
		{ID: uuid.New(), Ref: "runner:r1/sb", Target: "docker", Remote: true},
	}}
	if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
		t.Fatalf("tick error %v, want none: a substrate that cannot report is no failure", err)
	}
	if got := srv.runUsage.readable(); !slices.Equal(got, []string{"docker"}) {
		t.Fatalf("known to report %v, want [docker]", got)
	}
	if err := srv.markEndedRunNoReading(t.Context(), us, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if len(us.marks) != 1 || !slices.Equal(us.marks[0], []string{"docker"}) {
		t.Errorf("sweep marks %v, want one with [docker]", us.marks)
	}
}

// A process that has read nothing marks nothing, and a substrate that says it cannot report is dropped from what is
// known; other failures leave what was known alone.
func TestRunUsageSubstrate_UnknownMarksNothing(t *testing.T) {
	var answer error
	srv, smp := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, answer })
	us := &targetStore{targets: []store.RunUsageTarget{{ID: uuid.New(), Ref: "local-1", Target: "docker"}}}
	if err := srv.markEndedRunNoReading(t.Context(), us, uuid.New()); err != nil || len(us.marks) != 0 {
		t.Fatalf("fresh process: err %v, marks %v; want no mark", err, us.marks)
	}
	if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
		t.Fatal(err)
	}
	answer = errors.New("transport blip")
	_ = srv.sampleRunUsage(t.Context(), us, smp)
	if got := srv.runUsage.readable(); !slices.Equal(got, []string{"docker"}) {
		t.Errorf("after a transport error known %v, want [docker] unchanged", got)
	}
	answer = fmt.Errorf("%w: no metrics", runner.ErrActivityUnavailable)
	if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
		t.Fatal(err)
	}
	if got := srv.runUsage.readable(); len(got) != 0 {
		t.Errorf("after a cannot-report answer known %v, want none", got)
	}
}

// The teardown read is an answer only when the call returned without error: an unregistered runner (offline), a
// transport failure, an interrupted call and a timeout are each unknown, and a run with no time left to read in is too.
func TestRunUsageSubstrate_TeardownReadAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		readable bool
	}{
		"answered with none":  {nil, true},
		"cannot report":       {fmt.Errorf("%w: x", runner.ErrActivityUnavailable), false},
		"unregistered runner": {fmt.Errorf("%w: no registered substrate", runner.ErrRunnerOffline), false},
		"transport":           {errors.New("link dropped"), false},
		"interrupted":         {context.Canceled, false},
		"timeout":             {context.DeadlineExceeded, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, tc.err })
			reading, readable := srv.teardownUsageSample(t.Context(), "local-1")
			if reading != nil || readable != tc.readable {
				t.Errorf("reading %v readable %v, want nil and %v", reading, readable, tc.readable)
			}
			if known := len(srv.runUsage.readable()) == 1; known != tc.readable {
				t.Errorf("substrate known to report = %v after the read, want %v", known, tc.readable)
			}
		})
	}
	t.Run("no time left", func(t *testing.T) {
		srv, _ := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, nil })
		ctx, cancel := context.WithDeadline(t.Context(), time.Now())
		defer cancel()
		if _, readable := srv.teardownUsageSample(ctx, "local-1"); readable {
			t.Error("readable with no time to read in, want false")
		}
	})
	t.Run("a remote's answer is not kept", func(t *testing.T) {
		srv, _ := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, nil })
		if _, readable := srv.teardownUsageSample(t.Context(), "runner:r1/sb"); !readable {
			t.Error("a remote answered with none, want readable")
		}
		if got := srv.runUsage.readable(); len(got) != 0 {
			t.Errorf("known %v after a remote's read, want none: only a local substrate's state is kept", got)
		}
	})
}

// routeError stands for the orchestrator's answer for a runner that is not registered: one error that is "cannot
// report" and, through its chain, runner offline.
type routeError struct{ err error }

func (e routeError) Error() string        { return "no substrate answered: " + e.err.Error() }
func (e routeError) Unwrap() error        { return e.err }
func (e routeError) Is(target error) bool { return target == runner.ErrActivityUnavailable }

// An expected offline or unregistered route does not fail the tick, alone or beside a read that answered; a failure
// that is its own entry of the join still does.
func TestRunUsageSubstrate_RouteUnavailableIsNotATickFailure(t *testing.T) {
	route := routeError{fmt.Errorf("%w: no registered substrate runner:x", runner.ErrRunnerOffline)}
	var answer error
	srv, smp := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, answer })
	us := &targetStore{targets: []store.RunUsageTarget{{ID: uuid.New(), Ref: "runner:x/sb", Target: "docker", Remote: true}}}

	answer = errors.Join(route)
	if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
		t.Errorf("tick error %v for an offline route alone, want none", err)
	}
	genuine := errors.New("runner link reset")
	answer = errors.Join(route, genuine)
	err := srv.sampleRunUsage(t.Context(), us, smp)
	if err == nil || !errors.Is(err, genuine) || errors.Is(err, runner.ErrRunnerOffline) {
		t.Errorf("tick error %v beside a genuine failure, want exactly the genuine one", err)
	}
}

// A substrate that answered once and then says at a run's end that it cannot report is unknown again: with no live
// run left to read, the sweep that follows marks nothing on the stale yes.
func TestRunUsageSubstrate_TeardownCannotReportClearsWhatWasKnown(t *testing.T) {
	var answer error
	srv, _ := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, answer })
	us := &targetStore{}
	if _, readable := srv.teardownUsageSample(t.Context(), "local-1"); !readable {
		t.Fatal("a read that answered with none must be readable")
	}
	answer = fmt.Errorf("%w: the metrics API is gone", runner.ErrActivityUnavailable)
	if _, readable := srv.teardownUsageSample(t.Context(), "local-2"); readable {
		t.Fatal("a cannot-report answer must not be readable")
	}
	if err := srv.markEndedRunNoReading(t.Context(), us, uuid.New()); err != nil || len(us.marks) != 0 {
		t.Errorf("sweep after the cannot-report teardown: err %v marks %v, want no mark", err, us.marks)
	}
}

// notAnsweredError stands for the orchestrator's answer for a ref a cut-off call left unread after other refs of the
// call had readings: it wraps the context error and is runner.ErrUsageNotAnswered, never "cannot report".
type notAnsweredError struct{ err error }

func (e notAnsweredError) Error() string        { return "usage read was cut off: " + e.err.Error() }
func (e notAnsweredError) Unwrap() error        { return e.err }
func (e notAnsweredError) Is(target error) bool { return target == runner.ErrUsageNotAnswered }

// A read that was cut off, or failed in any way that is not a wholly cannot-report answer, says nothing about what a
// substrate can do: a local substrate already confirmed readable stays readable, and an unrelated ended run is still
// marked. A real cannot-report answer clears it (TestRunUsageSubstrate_UnknownMarksNothing).
func TestRunUsageSubstrate_CutOffReadLeavesCapabilityAlone(t *testing.T) {
	cannotReport := fmt.Errorf("%w: no metrics", runner.ErrActivityUnavailable)
	for name, answer := range map[string]error{
		"a cut-off with nothing read":           fmt.Errorf("orchestrator: usage read of docker: %w", context.DeadlineExceeded),
		"a sampler error at cut-off":            errors.Join(errors.New("list containers: deadline exceeded"), context.DeadlineExceeded),
		"a failed listing beside cannot-report": errors.Join(errors.New("list failed"), cannotReport),
	} {
		t.Run(name, func(t *testing.T) {
			var cur error
			srv, smp := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, cur })
			us := &targetStore{targets: []store.RunUsageTarget{{ID: uuid.New(), Ref: "local-1", Target: "docker"}}}
			if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil { // confirmed readable
				t.Fatal(err)
			}
			cur = answer
			if err := srv.sampleRunUsage(t.Context(), us, smp); err == nil {
				t.Error("a failed read must fail the tick, got no error")
			}
			if _, readable := srv.teardownUsageSample(t.Context(), "local-2"); readable {
				t.Error("a read that did not answer is unknown, not readable")
			}
			if got := srv.runUsage.readable(); !slices.Equal(got, []string{"docker"}) {
				t.Fatalf("known to report %v after the failed reads, want [docker] unchanged", got)
			}
			if err := srv.markEndedRunNoReading(t.Context(), us, uuid.New()); err != nil {
				t.Fatal(err)
			}
			if len(us.marks) != 1 || !slices.Equal(us.marks[0], []string{"docker"}) {
				t.Errorf("sweep marks %v, want the unrelated ended run marked with [docker]", us.marks)
			}
		})
	}
	t.Run("a wholly cannot-report answer clears it", func(t *testing.T) {
		var cur error
		srv, smp := substrateServer(func([]string) (map[string]runner.SandboxUsage, error) { return nil, cur })
		us := &targetStore{targets: []store.RunUsageTarget{{ID: uuid.New(), Ref: "local-1", Target: "docker"}}}
		if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
			t.Fatal(err)
		}
		cur = errors.Join(cannotReport, routeError{fmt.Errorf("%w: gone", runner.ErrRunnerOffline)})
		if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
			t.Fatalf("tick error %v for a wholly cannot-report answer, want none", err)
		}
		if got := srv.runUsage.readable(); len(got) != 0 {
			t.Errorf("known %v, want none after a cannot-report answer", got)
		}
	})
}

// The refs a cut-off call left unread, after others had readings, are no tick failure and touch no state; a genuine
// failure beside them still fails the tick; a cut-off with no reading does not hide behind them.
func TestRunUsageSubstrate_NotAnsweredAfterReadingsIsNoTickFailure(t *testing.T) {
	var answer error
	srv, smp := substrateServer(func(refs []string) (map[string]runner.SandboxUsage, error) {
		return map[string]runner.SandboxUsage{refs[0]: {}}, answer
	})
	us := &targetStore{targets: []store.RunUsageTarget{{ID: uuid.New(), Ref: "local-1", Target: "docker"}}}
	answer = errors.Join(notAnsweredError{context.DeadlineExceeded})
	if err := srv.sampleRunUsage(t.Context(), us, smp); err != nil {
		t.Errorf("tick error %v for unread refs after readings, want none", err)
	}
	genuine := errors.New("runner link reset")
	answer = errors.Join(notAnsweredError{context.DeadlineExceeded}, genuine)
	if err := srv.sampleRunUsage(t.Context(), us, smp); !errors.Is(err, genuine) || errors.Is(err, runner.ErrUsageNotAnswered) {
		t.Errorf("tick error %v, want exactly the genuine failure", err)
	}
	answer = fmt.Errorf("orchestrator: usage read of docker: %w", context.DeadlineExceeded)
	if err := srv.sampleRunUsage(t.Context(), us, smp); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("tick error %v, want a cut-off that read nothing to fail the tick", err)
	}
}
