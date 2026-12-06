// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// usageSubstrate is a fakeSubstrate that answers sandbox usage with reply, or by echoing one reading per ref.
type usageSubstrate struct {
	*fakeSubstrate
	mu    sync.Mutex
	calls [][]string
	err   error
	reply func(refs []string) map[string]runner.SandboxUsage
}

func (s *usageSubstrate) SampleUsage(_ context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	s.mu.Lock()
	s.calls = append(s.calls, slices.Clone(refs))
	s.mu.Unlock()
	if s.reply != nil {
		return s.reply(refs), s.err
	}
	return echoUsage(refs), s.err
}

func echoUsage(refs []string) map[string]runner.SandboxUsage {
	out := map[string]runner.SandboxUsage{}
	for _, r := range refs {
		out[r] = runner.SandboxUsage{Complete: true}
	}
	return out
}

// TestOrchestrator_SampleUsageRoutes: a local ref and two runners' refs each reach their own substrate, every
// reading carries its substrate's name, and one substrate's error keeps the others' readings.
func TestOrchestrator_SampleUsageRoutes(t *testing.T) {
	local := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "docker", refPrefix: "d-"}}
	a := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:A"}, err: errors.New("a failed")}
	b := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:B"}}
	plain := &fakeSubstrate{name: "vmm", refPrefix: "v-"}
	o := New(local, a, b, plain)
	o.mu.Lock()
	o.byRef["d-1"], o.byRef["v-1"] = local, plain
	o.mu.Unlock()

	got, err := o.SampleUsage(context.Background(), []string{"d-1", "runner:A/a1", "runner:B/b1", "v-1", "unrouted", "runner:C/c1"})
	// A's failure, and for each ref nothing answered for (a ref no substrate owns, a runner that is not registered) an
	// ErrActivityUnavailable naming it: not asked is not an empty answer. The sampler-less substrate's ref adds none.
	if err == nil || !strings.Contains(err.Error(), "a failed") || !errors.Is(err, runner.ErrActivityUnavailable) ||
		!errors.Is(err, runner.ErrRunnerOffline) || !strings.Contains(err.Error(), `"runner:C/c1"`) {
		t.Errorf("err = %v, want A's failure plus unavailable answers for the unrouted refs, the runner's offline among them", err)
	}
	for ref, origin := range map[string]string{"d-1": "docker", "runner:A/a1": "runner:A", "runner:B/b1": "runner:B"} {
		if got[ref].Origin != origin {
			t.Errorf("%s origin = %q, want %q", ref, got[ref].Origin, origin)
		}
	}
	if len(got) != 3 {
		t.Errorf("readings = %v, want d-1 and both runners' refs only", got)
	}
	if len(local.calls) != 1 || len(a.calls) != 1 || len(b.calls) != 1 {
		t.Errorf("calls local %v a %v b %v, want one each", local.calls, a.calls, b.calls)
	}
}

// TestOrchestrator_SampleUsageMembership: a reply with one unsolicited key is dropped whole even at the same size,
// a key naming another runner is dropped, and 257 refs to a runner make two calls of 256 and 1.
func TestOrchestrator_SampleUsageMembership(t *testing.T) {
	a := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:A"}, reply: func([]string) map[string]runner.SandboxUsage {
		return echoUsage([]string{"runner:A/a1", "runner:B/b1"})
	}}
	b := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:B"}}
	o := New(a, b)
	got, err := o.SampleUsage(context.Background(), []string{"runner:A/a1", "runner:A/a2", "runner:B/b1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["runner:A/a1"]; ok || got["runner:B/b1"].Origin != "runner:B" || len(got) != 1 {
		t.Errorf("A's same-size differing reply was not dropped whole: %v", got)
	}

	// A key in A's request set but prefixed for B is also refused: it is B's, not A's.
	a.reply = func([]string) map[string]runner.SandboxUsage { return echoUsage([]string{"runner:B/b1"}) }
	if got, _ := o.SampleUsage(context.Background(), []string{"runner:A/a1", "runner:B/b1"}); got["runner:B/b1"].Origin != "runner:B" {
		t.Errorf("a foreign-prefix key was credited to A: %v", got)
	}

	big := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:Z"}}
	o = New(big)
	refs := make([]string, 257)
	for i := range refs {
		refs[i] = fmt.Sprintf("runner:Z/%d", i)
	}
	got, err = o.SampleUsage(context.Background(), refs)
	if err != nil || len(got) != 257 {
		t.Fatalf("err %v readings %d", err, len(got))
	}
	if len(big.calls) != 2 || len(big.calls[0]) != 256 || len(big.calls[1]) != 1 {
		t.Errorf("calls = %d, want 256 then 1", len(big.calls))
	}
}

// TestOrchestrator_SampleUsageNoSampler: a ref on a substrate that cannot sample reads as "cannot report", never as
// "could report and found nothing", and a call that reached no sampler at all says so with ErrActivityUnavailable.
func TestOrchestrator_SampleUsageNoSampler(t *testing.T) {
	plain := &fakeSubstrate{name: "vmm", refPrefix: "v-"}
	o := New(plain)
	o.mu.Lock()
	o.byRef["v-1"] = plain
	o.mu.Unlock()
	got, err := o.SampleUsage(context.Background(), []string{"v-1"})
	if !errors.Is(err, runner.ErrActivityUnavailable) || len(got) != 0 {
		t.Errorf("a ref on a substrate with no sampler: %v, %v; want no reading and ErrActivityUnavailable", got, err)
	}
	two := New(plain, &fakeSubstrate{name: "vmm2", refPrefix: "w-"})
	if got, err := two.SampleUsage(context.Background(), []string{"unrouted"}); !errors.Is(err, runner.ErrActivityUnavailable) || len(got) != 0 {
		t.Errorf("a ref no substrate owns: %v, %v; want no reading and ErrActivityUnavailable, not an empty success", got, err)
	}
}

// TestOrchestrator_SampleUsageUnregisteredRunner: a runner's ref whose substrate is not registered is not "could
// report and found nothing" (the ref was never asked): the error is both ErrRunnerOffline and ErrActivityUnavailable,
// alone or beside another ref that was answered. A call cut off by its context is TestOrchestrator_SampleUsageCutOff.
func TestOrchestrator_SampleUsageUnregisteredRunner(t *testing.T) {
	a := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:A"}}
	o := New(a)
	got, err := o.SampleUsage(context.Background(), []string{"runner:C/c1"})
	if !errors.Is(err, runner.ErrRunnerOffline) || !errors.Is(err, runner.ErrActivityUnavailable) || len(got) != 0 {
		t.Errorf("unregistered runner: %v, %v; want no reading, ErrRunnerOffline and ErrActivityUnavailable", got, err)
	}
	// The answer for the unregistered runner is one entry of the join with one chain, so a caller that drops "cannot
	// report" entries drops all of it (and keeps a failure that is its own entry).
	if j, ok := err.(interface{ Unwrap() []error }); !ok {
		t.Errorf("err %T is not a join", err)
	} else {
		for _, e := range j.Unwrap() {
			if _, multi := e.(interface{ Unwrap() []error }); multi {
				t.Errorf("entry %T wraps several errors; the route answer must be one chain", e)
			}
		}
	}
	got, err = o.SampleUsage(context.Background(), []string{"runner:A/a1", "runner:C/c1"})
	if !errors.Is(err, runner.ErrRunnerOffline) || got["runner:A/a1"].Origin != "runner:A" || len(got) != 1 {
		t.Errorf("one registered, one not: %v, %v; want A's reading and the offline error", got, err)
	}
}

// TestOrchestrator_SampleUsageCutOff: a call cut off by its context is never "cannot report". A substrate that
// returned no reading at all fails with an error wrapping the context error, whatever its sampler returned; one that
// returned some readings keeps them and its unread refs are runner.ErrUsageNotAnswered, naming only those refs; a
// substrate whose every ref was read says nothing.
func TestOrchestrator_SampleUsageCutOff(t *testing.T) {
	a := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:A"}}
	partial := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:P"}, reply: func(refs []string) map[string]runner.SandboxUsage {
		return echoUsage(refs[:1])
	}}
	empty := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:E"}, reply: func([]string) map[string]runner.SandboxUsage { return nil }}
	failing := &usageSubstrate{fakeSubstrate: &fakeSubstrate{name: "runner:F"}, reply: func([]string) map[string]runner.SandboxUsage { return nil },
		err: errors.New("list containers: deadline exceeded")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("no reading at all", func(t *testing.T) {
		_, err := New(empty).SampleUsage(ctx, []string{"runner:E/e1"})
		if !errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrActivityUnavailable) || errors.Is(err, runner.ErrUsageNotAnswered) {
			t.Errorf("err %v, want a plain error wrapping context.Canceled: it is a failed call, not cannot-report and not a partial one", err)
		}
	})
	t.Run("a sampler error at cut-off still surfaces", func(t *testing.T) {
		_, err := New(failing).SampleUsage(ctx, []string{"runner:F/f1"})
		if err == nil || !strings.Contains(err.Error(), "list containers: deadline exceeded") || !errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrActivityUnavailable) {
			t.Errorf("err %v, want the sampler's own error and the cut-off, neither cannot-report", err)
		}
	})
	t.Run("some readings", func(t *testing.T) {
		got, err := New(partial).SampleUsage(ctx, []string{"runner:P/p1", "runner:P/p2"})
		if got["runner:P/p1"].Origin != "runner:P" || len(got) != 1 {
			t.Errorf("readings %v, want the one that arrived", got)
		}
		if !errors.Is(err, runner.ErrUsageNotAnswered) || !errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrActivityUnavailable) ||
			!strings.Contains(err.Error(), `"runner:P/p2"`) || strings.Contains(err.Error(), `"runner:P/p1"`) {
			t.Errorf("err %v, want ErrUsageNotAnswered wrapping context.Canceled for p2 only, never cannot-report", err)
		}
	})
	t.Run("every ref read", func(t *testing.T) {
		if _, err := New(a).SampleUsage(ctx, []string{"runner:A/a1"}); err != nil {
			t.Errorf("a cut-off after every ref was read: %v, want none", err)
		}
	})
	t.Run("one group's readings do not hide another's failure", func(t *testing.T) {
		got, err := New(partial, empty).SampleUsage(ctx, []string{"runner:P/p1", "runner:P/p2", "runner:E/e1"})
		if len(got) != 1 || err == nil || !strings.Contains(err.Error(), "runner:E") {
			t.Errorf("readings %v err %v, want P's reading and an error naming runner:E", got, err)
		}
	})
}
