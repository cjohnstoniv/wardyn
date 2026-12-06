// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// endRunNoReading ends the fixture run with a teardown whose usage read is sample's, and returns what the run
// reads afterwards.
func endRunNoReading(t *testing.T, sample func(context.Context, []string) (map[string]runner.SandboxUsage, error), prepare func(t *testing.T, cfg Config, run types.AgentRun)) (*types.RunUsage, Config, *usageRunner, types.AgentRun) {
	t.Helper()
	pool, cfg, run, ur := usageFixture(t, sample)
	ownedRun(t, pool, run.ID)
	if prepare != nil {
		prepare(t, cfg, run)
	}
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	srv := New(cfg)
	_ = srv.finalizeRunEffects(t.Context(), run.ID, got.SandboxRef, "run.complete", nil, false, false)
	srv.WaitBackground()
	return usageOf(t, cfg, run.ID), cfg, ur, run
}

func wantNoReadingMark(t *testing.T, what string, u *types.RunUsage) {
	t.Helper()
	if u == nil {
		t.Fatalf("%s: usage absent, want the no-reading mark", what)
	}
	b, _ := json.Marshal(u)
	if string(b) != `{"final":true,"memory_unmeasured":true}` {
		t.Errorf("%s: served %s, want only final and memory_unmeasured", what, b)
	}
}

// A run that ends when the substrate's read finds nothing (the metrics API has not scraped it yet, so its answer
// has no entry for the run), fails, or returns a reading with no usable part reads memory_unmeasured and final with
// no figure, and counts once as unmeasured and never as a CPU sample.
func TestRunUsage_EndedWithNoReadingIsMarked(t *testing.T) {
	for name, sample := range map[string]func(context.Context, []string) (map[string]runner.SandboxUsage, error){
		"no entry for the run": func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil },
		"read failed": func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
			return nil, errors.New("metrics down")
		},
		"no usable part": func(_ context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
			return map[string]runner.SandboxUsage{refs[0]: usageReading()}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			u, cfg, _, run := endRunNoReading(t, sample, nil)
			wantNoReadingMark(t, name, u)
			// The run's sandbox is released, so the sweep takes its one observation.
			if _, err := cfg.Store.(store.PG).Pool.Exec(t.Context(), `UPDATE agent_runs SET sandbox_ref = '' WHERE id = $1`, run.ID); err != nil {
				t.Fatal(err)
			}
			if err := New(cfg).runUsageTick(t.Context()); err != nil {
				t.Fatal(err)
			}
			aggs, _ := cfg.Store.(store.PG).RunUsageAggregates(t.Context())
			if len(aggs) != 1 || aggs[0].Metric != types.RunUsageMetricUnmeasured || aggs[0].Count != 1 {
				t.Errorf("aggregates %+v, want the one run counted unmeasured and no CPU sample", aggs)
			}
		})
	}
}

// Where no reading is possible the run stays without usage: a substrate that says it cannot report, a macOS VM run, and a
// run that ended before it had a sandbox.
func TestRunUsage_DocumentedAbsentCasesStayAbsent(t *testing.T) {
	t.Run("substrate cannot report", func(t *testing.T) {
		u, _, _, _ := endRunNoReading(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
			return nil, runner.ErrActivityUnavailable
		}, nil)
		if u != nil {
			t.Errorf("usage %+v from a substrate that cannot report, want none", u)
		}
	})
	t.Run("macOS VM run", func(t *testing.T) {
		u, _, _, _ := endRunNoReading(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil },
			func(t *testing.T, cfg Config, run types.AgentRun) {
				if _, err := cfg.Store.(store.PG).Pool.Exec(t.Context(), `UPDATE agent_runs SET machine_kind = 'macos_vm' WHERE id = $1`, run.ID); err != nil {
					t.Fatal(err)
				}
			})
		if u != nil {
			t.Errorf("usage %+v for a macOS VM run with no reading, want none", u)
		}
	})
	t.Run("ended before a sandbox was acquired", func(t *testing.T) {
		_, cfg, run, ur := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
			return nil, errors.New("must not be asked")
		})
		srv := New(cfg)
		_ = srv.finalizeRunEffects(t.Context(), run.ID, "", "run.fail", nil, false, false)
		srv.WaitBackground()
		if n := ur.calls.Load(); n != 0 {
			t.Errorf("the substrate was asked %d times for a run with no sandbox, want 0", n)
		}
		if u := usageOf(t, cfg, run.ID); u != nil {
			t.Errorf("usage %+v for a run that never had a sandbox, want none", u)
		}
	})
}

// A run that already holds a reading is not replaced by the mark: a CPU-only sample keeps its source, figures and time
// when its teardown read finds nothing.
func TestRunUsage_NoTeardownReadKeepsACPUOnlySample(t *testing.T) {
	var ref string
	var tick bool
	sample := func(_ context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
		if !tick {
			return nil, nil
		}
		part := usageCounter("c1", 3, time.Now(), 9<<20)
		return map[string]runner.SandboxUsage{refs[0]: {Parts: []runner.UsagePart{part}, Origin: "docker"}}, nil // incomplete: no peak
	}
	pool, cfg, run, _ := usageFixture(t, sample)
	ownedRun(t, pool, run.ID)
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	ref = got.SandboxRef
	srv := New(cfg)
	tick = true
	if err := srv.runUsageTick(t.Context()); err != nil {
		t.Fatal(err)
	}
	tick = false
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	_ = srv.finalizeRunEffects(t.Context(), run.ID, ref, "run.complete", nil, false, false)
	srv.WaitBackground()
	u := usageOf(t, cfg, run.ID)
	if u == nil || u.Source != types.RunUsageSourceCgroup || u.CPUSeconds != 3 || u.SampledAt.IsZero() || u.Final || !u.MemoryUnmeasured {
		t.Errorf("usage %+v, want the CPU-only sample as the tick wrote it, not final", u)
	}
}

// releasedRun moves the fixture run from RUNNING to state and releases its ref with release: the end every stop path
// other than the teardown tail leaves, with no usage read and no mark. The sweep is what finds it.
func releasedRun(t *testing.T, cfg Config, run types.AgentRun, state types.RunState, release func(*testing.T, *Server, types.AgentRun)) {
	t.Helper()
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunRunning, state); err != nil || !ok {
		t.Fatal(ok, err)
	}
	release(t, New(cfg), run)
}

// Every way a sandbox ends that does not wait on a usage read leaves an ended run the sweep marks: an operator kill (the
// kill tail), a recovery that only clears the ref (the orphan and forced paths, reconcile), and the idle and age
// stops. The sweep marks it once and counts it once as unmeasured, never as a CPU sample.
func TestRunUsage_SweepMarksRunsEndedWithoutATeardownRead(t *testing.T) {
	for name, release := range map[string]func(*testing.T, *Server, types.AgentRun){
		"operator kill": func(t *testing.T, srv *Server, run types.AgentRun) {
			cur, _ := srv.cfg.Store.GetRun(t.Context(), run.ID)
			srv.killTeardownTail(t.Context(), cur, types.ActorHuman, "operator", nil, false)
			if got, _ := srv.cfg.Store.GetRun(t.Context(), run.ID); got.SandboxRef != "" {
				t.Fatalf("the kill left the ref %q, want it cleared", got.SandboxRef)
			}
		},
		"ref cleared by a recovery": func(t *testing.T, srv *Server, run types.AgentRun) {
			if err := srv.clearSandboxRef(t.Context(), run.ID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool, cfg, run, _ := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil })
			ownedRun(t, pool, run.ID)
			releasedRun(t, cfg, run, types.RunKilled, release)
			if u := usageOf(t, cfg, run.ID); u != nil {
				t.Fatalf("usage %+v before the sweep, want none: nothing read at this end", u)
			}
			srv := New(cfg)
			for range 2 { // a second tick finds nothing more to do
				if err := srv.runUsageTick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			wantNoReadingMark(t, name, usageOf(t, cfg, run.ID))
			aggs, _ := cfg.Store.(store.PG).RunUsageAggregates(t.Context())
			if len(aggs) != 1 || aggs[0].Metric != types.RunUsageMetricUnmeasured || aggs[0].Count != 1 {
				t.Errorf("aggregates %+v, want the one run counted unmeasured and no CPU sample", aggs)
			}
		})
	}
}

// failingMarkStore refuses the first n teardown marks, as a store that blips does.
type failingMarkStore struct {
	store.PG
	fail atomic.Int32
}

func (f *failingMarkStore) MarkRunUsageNoReading(ctx context.Context, id uuid.UUID, ref string) (bool, error) {
	if f.fail.Add(-1) >= 0 {
		return false, errors.New("store blipped")
	}
	return f.PG.MarkRunUsageNoReading(ctx, id, ref)
}

// A transient failure of the teardown's mark write is healed by the sweep: the run reads final and unmeasured after the
// next tick, and counts once.
func TestRunUsage_MarkWriteFailureHealsAtTheSweep(t *testing.T) {
	pool, cfg, run, _ := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil })
	ownedRun(t, pool, run.ID)
	fs := &failingMarkStore{PG: cfg.Store.(store.PG)}
	fs.fail.Store(1)
	cfg.Store = fs
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	srv := New(cfg)
	_ = srv.finalizeRunEffects(t.Context(), run.ID, got.SandboxRef, "run.complete", nil, false, false)
	srv.WaitBackground()
	if u := usageOf(t, cfg, run.ID); u != nil {
		t.Fatalf("usage %+v after a failed mark write, want none yet", u)
	}
	if err := srv.runUsageTick(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantNoReadingMark(t, "after the sweep", usageOf(t, cfg, run.ID))
	if c := aggCountOf(t, cfg, types.RunUsageMetricUnmeasured); c != 1 {
		t.Errorf("unmeasured count %d, want 1", c)
	}
}

func aggCountOf(t *testing.T, cfg Config, metric string) int64 {
	t.Helper()
	aggs, err := cfg.Store.(interface {
		RunUsageAggregates(context.Context) ([]types.RunUsageAggregate, error)
	}).RunUsageAggregates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range aggs {
		if a.Metric == metric {
			return a.Count
		}
	}
	return 0
}

// The sweep does not mark where no reading is possible: a substrate that answered "cannot report" and a macOS VM run
// stay without usage, and are still counted once as unmeasured. A remote runner's run is pinned in the store test.
func TestRunUsage_SweepLeavesRunsWhereNoReadingIsPossible(t *testing.T) {
	cases := map[string]struct {
		sample  func(context.Context, []string) (map[string]runner.SandboxUsage, error)
		prepare string
		live    bool // a live run's tick is what tells the sweep the substrate cannot report
	}{
		"substrate cannot report": {sample: func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
			return nil, runner.ErrActivityUnavailable
		}, live: true},
		"macOS VM run": {sample: func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil },
			prepare: `UPDATE agent_runs SET machine_kind = 'macos_vm' WHERE id = $1`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pool, cfg, run, _ := usageFixture(t, c.sample)
			if c.prepare != "" {
				if _, err := pool.Exec(t.Context(), c.prepare, run.ID); err != nil {
					t.Fatal(err)
				}
			}
			ownedRun(t, pool, run.ID)
			srv := New(cfg)
			if c.live { // one tick with the run live: the substrate answers that it cannot report
				if err := srv.runUsageTick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			releasedRun(t, cfg, run, types.RunKilled, func(t *testing.T, srv *Server, run types.AgentRun) {
				if err := srv.clearSandboxRef(t.Context(), run.ID); err != nil {
					t.Fatal(err)
				}
			})
			if err := srv.runUsageTick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if u := usageOf(t, cfg, run.ID); u != nil {
				t.Errorf("usage %+v where no reading is possible, want none", u)
			}
			if n := aggCountOf(t, cfg, types.RunUsageMetricUnmeasured); n != 1 {
				t.Errorf("unmeasured count %d, want 1", n)
			}
		})
	}
}

// A held start that failed after it acquired its ref ends in the teardown tail, which marks it when the substrate can
// report. The observation is scoped to runs that reached RUNNING, so it is never counted in the aggregates, and a
// second teardown changes nothing.
func TestRunUsage_StrandedGatedStartIsMarkedNotCounted(t *testing.T) {
	pool, cfg, run, _ := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) { return nil, nil })
	if _, err := pool.Exec(t.Context(), `UPDATE agent_runs SET state = 'STARTING' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunStarting, types.RunFailed); err != nil || !ok {
		t.Fatal(ok, err)
	}
	srv := New(cfg)
	for range 2 {
		_ = srv.finalizeRunEffects(t.Context(), run.ID, got.SandboxRef, "run.reconcile", nil, false, false)
	}
	srv.WaitBackground()
	wantNoReadingMark(t, "stranded start", usageOf(t, cfg, run.ID))
	if err := srv.runUsageTick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if aggs, _ := cfg.Store.(store.PG).RunUsageAggregates(t.Context()); len(aggs) != 0 {
		t.Errorf("aggregates %+v for a run that never reached RUNNING, want none", aggs)
	}
}
