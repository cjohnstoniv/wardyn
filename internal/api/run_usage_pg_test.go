// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// usageRunner is a runner whose usage read is the test's: sample answers SampleUsage, and its calls are counted.
type usageRunner struct {
	*runnerExitTailProbe
	sample func(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error)
	calls  atomic.Int32
}

func (u *usageRunner) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	u.calls.Add(1)
	return u.sample(ctx, refs)
}

func usageReading(parts ...runner.UsagePart) runner.SandboxUsage {
	return runner.SandboxUsage{Parts: parts, Complete: true, Origin: "docker"}
}

func usageCounter(inst string, total float64, at time.Time, ws int64) runner.UsagePart {
	return runner.UsagePart{Instance: inst, CPUSecondsTotal: &total, At: at, WorkingSetBytes: ws}
}

// usageFixture is runnerExitAPIFixture with a usage runner in place of its probe.
func usageFixture(t *testing.T, sample func(context.Context, []string) (map[string]runner.SandboxUsage, error)) (*pgxpool.Pool, Config, types.AgentRun, *usageRunner) {
	t.Helper()
	pool, cfg, _, run, _, probe := runnerExitAPIFixture(t)
	ur := &usageRunner{runnerExitTailProbe: probe, sample: sample}
	cfg.Runner = ur
	return pool, cfg, run, ur
}

func ownedRun(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	// The fixture run is created RUNNING; the owed bit is the STARTING to RUNNING move's, so take that move.
	st := store.NewPG(pool)
	if _, err := pool.Exec(t.Context(), `UPDATE agent_runs SET state = 'STARTING' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.UpdateRunStateIf(t.Context(), id, types.RunStarting, types.RunRunning); err != nil || !ok {
		t.Fatalf("running: %v, %v", ok, err)
	}
}

func usageOf(t *testing.T, cfg Config, id uuid.UUID) *types.RunUsage {
	t.Helper()
	r, err := cfg.Store.GetRun(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r.Usage
}

// A lock the database no longer holds, found lost during the read, skips the stop and writes nothing: another
// replica may own the run, and its tail takes its own reading.
func TestRunUsage_TeardownSampleLockLostDuringSample(t *testing.T) {
	var lost atomic.Bool
	was := lockLost
	lockLost = func(context.Context) bool { return lost.Load() }
	t.Cleanup(func() { lockLost = was })
	var ref string
	_, cfg, run, ur := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
		lost.Store(true)
		return map[string]runner.SandboxUsage{ref: usageReading(usageCounter("c1", 5, time.Now(), 1<<20))}, nil
	})
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	ref = got.SandboxRef
	srv := New(cfg)
	err := srv.finalizeRunEffects(t.Context(), run.ID, ref, "run.complete", nil, false, false)
	if !errors.Is(err, db.ErrLockLost) {
		t.Errorf("finalize = %v, want it to say the sandbox was not stopped", err)
	}
	if n := ur.runnerExitTailProbe.calls.Load(); n != 0 {
		t.Errorf("StopSandbox reached %d times with the lock lost during the read, want 0", n)
	}
	if u := usageOf(t, cfg, run.ID); u != nil {
		t.Errorf("a usage reading %+v was written with the lock lost", u)
	}
	srv.WaitBackground()
}

// An end hold that runs out during the read skips the stop, but the reading is a measurement: it is written, behind
// the same ref check.
func TestRunUsage_TeardownSampleHoldExpiresDuringSample(t *testing.T) {
	var ref string
	_, cfg, run, ur := usageFixture(t, func(ctx context.Context, _ []string) (map[string]runner.SandboxUsage, error) {
		if dl, ok := holdDeadline(ctx); ok {
			time.Sleep(time.Until(dl) + 50*time.Millisecond) // a read that ignores its ctx and returns after the hold
		}
		return map[string]runner.SandboxUsage{ref: usageReading(usageCounter("c1", 5, time.Now(), 1<<20))}, nil
	})
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	ref = got.SandboxRef
	srv := New(cfg)
	ctx := withHoldDeadline(t.Context(), time.Now().Add(1500*time.Millisecond))
	if err := srv.finalizeRunEffects(ctx, run.ID, ref, "run.complete", nil, false, false); !errors.Is(err, errHoldPassed) {
		t.Errorf("finalize = %v, want the hold's end", err)
	}
	if n := ur.runnerExitTailProbe.calls.Load(); n != 0 {
		t.Errorf("StopSandbox reached %d times after the hold ran out, want 0", n)
	}
	if u := usageOf(t, cfg, run.ID); u == nil || u.CPUSeconds != 5 || !u.Final {
		t.Errorf("usage %+v, want the reading written, final", u)
	}
	srv.WaitBackground()
}

// A read that never returns delays the stop by no more than the 3 s bound, and the run is stopped with no usage: a read
// that timed out is not an answer, so nothing says the substrate could report and found nothing.
func TestRunUsage_TeardownReadIsBounded(t *testing.T) {
	var remaining time.Duration
	_, cfg, run, ur := usageFixture(t, func(ctx context.Context, _ []string) (map[string]runner.SandboxUsage, error) {
		dl, _ := ctx.Deadline()
		remaining = time.Until(dl)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	srv := New(cfg)
	start := time.Now()
	_ = srv.finalizeRunEffects(t.Context(), run.ID, got.SandboxRef, "run.complete", nil, false, false)
	if remaining <= 0 || remaining > runUsageTeardownRead+100*time.Millisecond {
		t.Errorf("the read was given %v, want at most %v", remaining, runUsageTeardownRead)
	}
	if took := time.Since(start); took > runUsageTeardownRead+4*time.Second {
		t.Errorf("finalize took %v with a read that never returns", took)
	}
	if n := ur.runnerExitTailProbe.calls.Load(); n != 1 {
		t.Errorf("StopSandbox reached %d times, want 1", n)
	}
	if u := usageOf(t, cfg, run.ID); u != nil {
		t.Errorf("usage %+v after a read that timed out, want none: it was not an answer", u)
	}
	srv.WaitBackground()
}

// WARDYN_RUN_USAGE=off asks the substrate nothing, at a tick or at teardown, and still counts an ended run as
// unmeasured.
func TestRunUsage_OffStartsNothing(t *testing.T) {
	pool, cfg, run, ur := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
		return nil, errors.New("must not be asked")
	})
	cfg.RunUsageOff = true
	ownedRun(t, pool, run.ID)
	srv := New(cfg)
	got, _ := cfg.Store.GetRun(t.Context(), run.ID)
	if err := srv.runUsageTick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if ok, err := cfg.Store.UpdateRunStateIf(t.Context(), run.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	_ = srv.finalizeRunEffects(t.Context(), run.ID, got.SandboxRef, "run.complete", nil, false, false)
	if err := srv.runUsageTick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := ur.calls.Load(); n != 0 {
		t.Errorf("the substrate was asked %d times with usage off, want 0", n)
	}
	aggs, _ := cfg.Store.(store.PG).RunUsageAggregates(t.Context())
	if len(aggs) != 1 || aggs[0].Metric != types.RunUsageMetricUnmeasured || aggs[0].Count != 1 {
		t.Errorf("aggregates %+v, want the one run counted unmeasured", aggs)
	}
	if u := usageOf(t, cfg, run.ID); u != nil {
		t.Errorf("usage %+v with WARDYN_RUN_USAGE=off, want none", u)
	}
	srv.WaitBackground()
}

// The sweep counts a released run and a kept run past the settle time, counts a run with no reading as unmeasured, and
// leaves alone a kept run still inside it and a run that was never owed.
func TestRunUsage_ObserveSweep(t *testing.T) {
	pool := throwawayPGPool(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	mk := func(owed bool, ref string, endedAgo time.Duration, reading bool) uuid.UUID {
		r := newFinalizeRun()
		r.State = types.RunStarting
		if !owed {
			r.State = types.RunRunning
		}
		r, err := st.CreateRun(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetSandboxRef(ctx, r.ID, "sbx-"+r.ID.String()); err != nil {
			t.Fatal(err)
		}
		if owed {
			if ok, err := st.UpdateRunStateIf(ctx, r.ID, types.RunStarting, types.RunRunning); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		if reading {
			if _, err := st.ApplyRunUsage(ctx, r.ID, "sbx-"+r.ID.String(), usageReading(usageCounter("c", 30, time.Now(), 1<<27)), true); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := st.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = $2, ended_at = now() - $3::interval WHERE id = $1`,
			r.ID, ref, fmt.Sprintf("%d seconds", int(endedAgo.Seconds()))); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	mk(true, "", time.Minute, true)                    // released, measured
	mk(true, "", time.Minute, false)                   // released, unmeasured
	mk(true, "kept", runUsageSettle+time.Minute, true) // kept past the settle time
	young := mk(true, "kept", time.Minute, true)       // kept, still inside it
	mk(false, "", time.Hour, true)                     // never owed
	srv := New(Config{Store: st})
	if err := srv.observeRunUsage(ctx, st); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	aggs, _ := st.RunUsageAggregates(ctx)
	for _, a := range aggs {
		counts[a.Metric] += a.Count
	}
	if counts[types.RunUsageMetricCPU] != 2 || counts[types.RunUsageMetricMemory] != 2 || counts[types.RunUsageMetricUnmeasured] != 1 {
		t.Errorf("counted %v, want 2 measured and 1 unmeasured: not the young kept run, nor the one never owed", counts)
	}
	var owed bool
	if err := pool.QueryRow(ctx, `SELECT usage_unobserved FROM agent_runs WHERE id = $1`, young).Scan(&owed); err != nil || !owed {
		t.Errorf("the kept run inside the settle time: owed %v, %v; want still owed", owed, err)
	}
}

// A Mac runner that does not know the call gives no reading, and the run it held is counted as unmeasured. The stand-in
// answers as the remote substrate does for an older runner: no reading and ErrActivityUnavailable.
func TestRunUsage_OldMacRunnerNoReading(t *testing.T) {
	pool, cfg, run, ur := usageFixture(t, func(context.Context, []string) (map[string]runner.SandboxUsage, error) {
		return nil, fmt.Errorf("%w: runner does not answer sandbox_usage", runner.ErrActivityUnavailable)
	})
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET machine_kind = 'macos_vm' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	ownedRun(t, pool, run.ID)
	srv := New(cfg)
	if err := srv.runUsageTick(ctx); err != nil {
		t.Fatal(err)
	}
	if ur.calls.Load() != 1 {
		t.Fatalf("the runner was asked %d times, want 1", ur.calls.Load())
	}
	st := cfg.Store.(store.PG)
	if _, err := st.UpdateRunStateIf(ctx, run.ID, types.RunRunning, types.RunStopped); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxRef(ctx, run.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := srv.runUsageTick(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usageOf(t, cfg, run.ID); u != nil {
		t.Errorf("usage %+v from a runner that gave none", u)
	}
	aggs, _ := st.RunUsageAggregates(ctx)
	if len(aggs) != 1 || aggs[0].Metric != types.RunUsageMetricUnmeasured || aggs[0].Count != 1 {
		t.Errorf("aggregates %+v, want one unmeasured run", aggs)
	}
}

// A usage store that cannot be read leaves the four aggregate families out of the scrape, never zero, and the
// in-process tick histogram stays.
type brokenUsageStore struct{ PG store.PG }

func (brokenUsageStore) RunUsageAggregates(context.Context) ([]types.RunUsageAggregate, error) {
	return nil, errors.New("store down")
}

func TestRunUsageAggregates_Exposition(t *testing.T) {
	pool := throwawayPGPool(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	r := newFinalizeRun()
	r.State = types.RunStarting
	r, err := st.CreateRun(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxRef(ctx, r.ID, "sbx"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateRunStateIf(ctx, r.ID, types.RunStarting, types.RunRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyRunUsage(ctx, r.ID, "sbx", usageReading(usageCounter("c", 90, time.Now(), 300<<20)), true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxRef(ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ObserveRunUsage(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	srv := New(Config{Store: st})
	body := string(srv.MetricsText(ctx))
	for _, want := range []string{
		`wardyn_run_cpu_usage_seconds_bucket{confinement_class="CC1",source="cgroup",le="60"} 0`,
		`wardyn_run_cpu_usage_seconds_bucket{confinement_class="CC1",source="cgroup",le="300"} 1`,
		`wardyn_run_cpu_usage_seconds_bucket{confinement_class="CC1",source="cgroup",le="+Inf"} 1`,
		`wardyn_run_cpu_usage_seconds_sum{confinement_class="CC1",source="cgroup"} 90`,
		`wardyn_run_cpu_usage_seconds_count{confinement_class="CC1",source="reserved"} 0`,
		`wardyn_run_memory_working_set_peak_bytes_bucket{confinement_class="CC1",source="cgroup",le="268435456"} 0`,
		`wardyn_run_memory_working_set_peak_bytes_bucket{confinement_class="CC1",source="cgroup",le="536870912"} 1`,
		`wardyn_run_usage_unmeasured_total{confinement_class="CC3"} 0`,
		`wardyn_run_usage_partial_total{confinement_class="unknown"} 0`,
		"# TYPE wardyn_run_usage_tick_seconds histogram",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}
	if n := strings.Count(body, "wardyn_run_cpu_usage_seconds_count{"); n != 16 {
		t.Errorf("%d cpu label sets, want 4 classes x 4 sources", n)
	}
	broken := New(Config{Store: overPG(brokenUsageStore{st})})
	down := string(broken.MetricsText(ctx))
	if strings.Contains(down, "wardyn_run_cpu_usage_seconds") || strings.Contains(down, "wardyn_run_usage_unmeasured_total") {
		t.Error("usage families were written while the aggregate table could not be read")
	}
	if !strings.Contains(down, "wardyn_run_usage_tick_seconds_count 0") {
		t.Error("the tick histogram is missing while the store is down")
	}
}

// Two ticks with a proxy replaced between them, a teardown reading, and the sweep: the run reads the exact figures
// and /metrics shows them in the right class and source, with the 20 start-phase pairs, and a second run that never
// had a reading as unmeasured.
func TestRunUsage_APIAndMetricsEndToEnd(t *testing.T) {
	var reading atomic.Pointer[runner.SandboxUsage]
	var ref string
	pool, cfg, run, _ := usageFixture(t, func(_ context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
		if r := reading.Load(); r != nil && len(refs) > 0 && refs[0] == ref {
			return map[string]runner.SandboxUsage{ref: *r}, nil
		}
		return nil, nil
	})
	ctx := t.Context()
	st := cfg.Store.(store.PG)
	ownedRun(t, pool, run.ID)
	got, _ := st.GetRun(ctx, run.ID)
	ref = got.SandboxRef
	srv := New(cfg)
	const mib = 1 << 20
	now := time.Now()
	set := func(parts ...runner.UsagePart) { r := usageReading(parts...); reading.Store(&r) }

	set(usageCounter("agent", 10, now.Add(-2*time.Minute), 100*mib), usageCounter("proxy1", 2, now.Add(-2*time.Minute), 50*mib))
	if err := srv.runUsageTick(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usageOf(t, cfg, run.ID); u == nil || u.CPUSeconds != 12 || u.PeakMemoryBytes != 150*mib {
		t.Fatalf("after tick one: %+v, want 12 s and 150 MiB", u)
	}
	// The proxy is replaced: the agent keeps rising and the new proxy adds its whole total.
	set(usageCounter("agent", 14, now.Add(-time.Minute), 120*mib), usageCounter("proxy2", 1, now.Add(-time.Minute), 60*mib))
	if err := srv.runUsageTick(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usageOf(t, cfg, run.ID); u == nil || u.CPUSeconds != 17 || u.PeakMemoryBytes != 180*mib || u.Final {
		t.Fatalf("after tick two: %+v, want 17 s, 180 MiB, not final", u)
	}
	// The run ends: the teardown reads once more, the stop clears the ref, and the sweep counts the run.
	set(usageCounter("agent", 15, now, 130*mib), usageCounter("proxy2", 1.5, now, 60*mib))
	if ok, err := st.UpdateRunStateIf(ctx, run.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := srv.finalizeRunEffects(ctx, run.ID, ref, "run.complete", nil, false, false); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	// A second run reached RUNNING and ended with no reading at all.
	two := newFinalizeRun()
	two.State = types.RunStarting
	two, err := st.CreateRun(ctx, two)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]types.RunState{{types.RunStarting, types.RunRunning}, {types.RunRunning, types.RunFailed}} {
		if ok, err := st.UpdateRunStateIf(ctx, two.ID, step[0], step[1]); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if err := srv.runUsageTick(ctx); err != nil {
		t.Fatal(err)
	}

	w := do(t, srv, http.MethodGet, "/api/v1/runs/"+run.ID.String(), adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET run = %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Usage struct {
			CPUSeconds      float64   `json:"cpu_seconds"`
			PeakMemoryBytes int64     `json:"peak_memory_bytes"`
			Source          string    `json:"source"`
			SampledAt       time.Time `json:"sampled_at"`
			Final           bool      `json:"final"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if u := body.Usage; u.CPUSeconds != 18.5 || u.PeakMemoryBytes != 190*mib || u.Source != "cgroup" || !u.Final || time.Since(u.SampledAt) > time.Minute {
		t.Errorf("GET /runs/{id} usage = %+v, want 18.5 s, 190 MiB, cgroup, final", u)
	}

	m := do(t, srv, http.MethodGet, "/metrics", adminToken, "").Body.String()
	for _, want := range []string{
		`wardyn_run_cpu_usage_seconds_bucket{confinement_class="CC1",source="cgroup",le="10"} 0`,
		`wardyn_run_cpu_usage_seconds_bucket{confinement_class="CC1",source="cgroup",le="60"} 1`,
		`wardyn_run_cpu_usage_seconds_sum{confinement_class="CC1",source="cgroup"} 18.5`,
		`wardyn_run_cpu_usage_seconds_count{confinement_class="CC1",source="cgroup"} 1`,
		`wardyn_run_memory_working_set_peak_bytes_bucket{confinement_class="CC1",source="cgroup",le="134217728"} 0`,
		`wardyn_run_memory_working_set_peak_bytes_bucket{confinement_class="CC1",source="cgroup",le="268435456"} 1`,
		`wardyn_run_usage_unmeasured_total{confinement_class="CC1"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}
	if n := strings.Count(m, "wardyn_run_start_phase_seconds_count{"); n != 20 {
		t.Errorf("%d start-phase pairs, want 20", n)
	}
	if !strings.Contains(m, "wardyn_run_usage_tick_seconds_count 3") {
		t.Errorf("tick histogram does not show the three ticks")
	}
	srv.WaitBackground()
}
