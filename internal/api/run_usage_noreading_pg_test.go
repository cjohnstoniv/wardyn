// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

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
