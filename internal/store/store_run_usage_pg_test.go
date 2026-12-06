// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const usageRef = "sbx-usage"

func usagePart(inst string, total float64, at time.Time, ws int64) runner.UsagePart {
	return runner.UsagePart{Instance: inst, CPUSecondsTotal: &total, At: at, WorkingSetBytes: ws}
}

func measuredUsage(parts ...runner.UsagePart) runner.SandboxUsage {
	return runner.SandboxUsage{Parts: parts, Complete: true, Origin: "docker"}
}

func reservedUsage(at time.Time) runner.SandboxUsage {
	return runner.SandboxUsage{Parts: []runner.UsagePart{usagePart("vm", 5, at, 1<<30)}, Complete: true, Origin: "runner:mac", Reserved: true}
}

// usageRun creates a run in state holding usageRef, of the machine kind.
func usageRun(t *testing.T, pg store.PG, state types.RunState, kind types.MachineKind) types.AgentRun {
	t.Helper()
	r := newRun(state)
	r.MachineKind = kind
	r, err := pg.CreateRun(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSandboxRef(context.Background(), r.ID, usageRef); err != nil {
		t.Fatal(err)
	}
	return r
}

// owedUsageRun is a run that reached RUNNING by the STARTING to RUNNING move, the only one that owes it its one
// usage observation (usage_unobserved); usageRun with RunRunning creates it already running, so it is never owed.
func owedUsageRun(t *testing.T, pg store.PG) types.AgentRun {
	t.Helper()
	r := usageRun(t, pg, types.RunStarting, "")
	if ok, err := pg.UpdateRunStateIf(context.Background(), r.ID, types.RunStarting, types.RunRunning); err != nil || !ok {
		t.Fatal(ok, err)
	}
	return r
}

type usageRow struct {
	cpu                   *float64
	peak                  *int64
	source                *string
	final, unobserved     bool
	overflow              int64
	counters              int
	observedAt, sampledAt *time.Time
}

func readUsage(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) usageRow {
	t.Helper()
	var u usageRow
	err := pool.QueryRow(context.Background(), `SELECT usage_cpu_seconds, usage_peak_memory_bytes, usage_source, usage_final,
		usage_unobserved, usage_overflow, COALESCE((SELECT count(*) FROM jsonb_object_keys(usage_counters)), 0), usage_observed_at, usage_sampled_at
		FROM agent_runs WHERE id = $1`, id).
		Scan(&u.cpu, &u.peak, &u.source, &u.final, &u.unobserved, &u.overflow, &u.counters, &u.observedAt, &u.sampledAt)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func aggCount(t *testing.T, pg store.PG, metric, class, source string) int64 {
	t.Helper()
	aggs, err := pg.RunUsageAggregates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range aggs {
		if a.Metric == metric && a.Class == class && a.Source == source {
			return a.Count
		}
	}
	return 0
}

// A reading for a ref the run no longer holds is not applied: not a reassigned run's, a cleared ref's, nor another
// runner's.
func TestApplyRunUsage_RefChanged(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunRunning, "")
	rd := measuredUsage(usagePart("c1", 4, time.Now(), 1<<20))
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, "an-old-ref", rd, false); err != nil || ok {
		t.Fatalf("a reading for an old ref: applied %v, %v; want not applied", ok, err)
	}
	if u := readUsage(t, pool, r.ID); u.source != nil || u.cpu != nil {
		t.Errorf("an old ref's reading wrote %+v", u)
	}
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, rd, false); err != nil || !ok {
		t.Fatalf("the current ref: applied %v, %v", ok, err)
	}
	if ok, err := pg.ApplyRunUsage(ctx, uuid.New(), usageRef, rd, false); !errors.Is(err, store.ErrNotFound) || ok {
		t.Errorf("a missing run: %v, %v; want ErrNotFound", ok, err)
	}
}

// The run's own machine kind chooses reserved or measured, on the first sample and at teardown, whatever the runner's
// flag says; a mismatch writes nothing.
func TestApplyRunUsage_KindBinding(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	now := time.Now()
	rate := 0.5
	zero := runner.SandboxUsage{Complete: true, Origin: "runner:mac", Reserved: true}
	rateRes := runner.SandboxUsage{Parts: []runner.UsagePart{{Instance: "vm", CPUCores: &rate, At: now, Window: time.Second}}, Complete: true, Origin: "runner:mac", Reserved: true}
	incomplete := reservedUsage(now)
	incomplete.Complete = false
	two := reservedUsage(now)
	two.Parts = append(two.Parts, usagePart("vm2", 1, now, 1))
	for _, final := range []bool{false, true} {
		for _, c := range []struct {
			name string
			kind types.MachineKind
			rd   runner.SandboxUsage
		}{
			{"reserved on a container", "", reservedUsage(now)},
			{"reserved on a linux vm", types.MachineLinuxVM, reservedUsage(now)},
			{"measured on a macos vm", types.MachineMacOSVM, measuredUsage(usagePart("c", 1, now, 1))},
			{"reserved zero parts", types.MachineMacOSVM, zero},
			{"reserved rate part", types.MachineMacOSVM, rateRes},
			{"reserved incomplete", types.MachineMacOSVM, incomplete},
			{"reserved two parts", types.MachineMacOSVM, two},
		} {
			r := usageRun(t, pg, types.RunRunning, c.kind)
			if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, c.rd, final); err != nil || ok {
				t.Errorf("%s (final %v): applied %v, %v; want not applied", c.name, final, ok, err)
			}
			if u := readUsage(t, pool, r.ID); u.source != nil || u.cpu != nil || u.final {
				t.Errorf("%s (final %v): wrote %+v", c.name, final, u)
			}
		}
		mac := usageRun(t, pg, types.RunRunning, types.MachineMacOSVM)
		if ok, err := pg.ApplyRunUsage(ctx, mac.ID, usageRef, reservedUsage(now), final); err != nil || !ok {
			t.Fatalf("a well-formed reserved reading (final %v): %v, %v", final, ok, err)
		}
		if u := readUsage(t, pool, mac.ID); u.source == nil || *u.source != types.RunUsageSourceReserved || u.final != final {
			t.Errorf("reserved reading stored %+v, want source reserved and final %v", u, final)
		}
	}
}

// A sample older than, or equal to, what an instance already gave adds nothing and lowers nothing.
func TestApplyRunUsage_StaleSampleNoop(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunRunning, "")
	t0 := time.Now().Add(-time.Minute)
	if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 10, t0, 100)), false); err != nil {
		t.Fatal(err)
	}
	before := readUsage(t, pool, r.ID)
	for _, p := range []runner.UsagePart{usagePart("c1", 5, t0.Add(-time.Second), 999), usagePart("c1", 10, t0, 999), usagePart("c1", 50, t0, 999)} {
		if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(p), false); err != nil {
			t.Fatal(err)
		}
		after := readUsage(t, pool, r.ID)
		if *after.cpu != *before.cpu || *after.peak != *before.peak || !after.sampledAt.Equal(*before.sampledAt) {
			t.Errorf("a stale sample %+v moved %+v to %+v", p, before, after)
		}
	}
}

// The same final reading applied twice is counted once.
func TestApplyRunUsage_RetryFinalNoDoubleCount(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunRunning, "")
	rd := measuredUsage(usagePart("c1", 7, time.Now(), 1<<20))
	for range 2 {
		if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, rd, true); err != nil {
			t.Fatal(err)
		}
	}
	if u := readUsage(t, pool, r.ID); *u.cpu != 7 || !u.final {
		t.Errorf("a final reading applied twice: cpu %v final %v, want 7 and true", *u.cpu, u.final)
	}
}

// Past 64 instance keys a run's later instances are not counted or stored, its overflow says how many were dropped,
// and an instance it already holds still adds its delta.
func TestApplyRunUsage_InstanceCapPersisted(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunRunning, "")
	base := time.Now().Add(-time.Hour)
	for tick := range 10 {
		var parts []runner.UsagePart
		for n := range 64 {
			parts = append(parts, usagePart(fmt.Sprintf("i%d-%d", tick, n), 1, base.Add(time.Duration(tick)*time.Second), 1))
		}
		if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(parts...), false); err != nil {
			t.Fatal(err)
		}
	}
	u := readUsage(t, pool, r.ID)
	if u.counters != 64 || *u.cpu != 64 || u.overflow != 576 {
		t.Fatalf("counters %d cpu %v overflow %d, want 64, 64 and 576", u.counters, *u.cpu, u.overflow)
	}
	if got, _ := pg.GetRun(ctx, r.ID); got.Usage == nil || !got.Usage.Partial {
		t.Errorf("usage %+v, want partial", got.Usage)
	}
	if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("i0-0", 3, base.Add(time.Minute), 1)), false); err != nil {
		t.Fatal(err)
	}
	if u := readUsage(t, pool, r.ID); *u.cpu != 66 {
		t.Errorf("an earlier instance read again: cpu %v, want 66 (its delta only)", *u.cpu)
	}
}

// partial is read back through GetRun's normal column list: a run with overflow reads partial, and a run that holds an
// instance key literally named overflow with none dropped does not.
func TestRunUsage_PartialSurvivesReread(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	a := usageRun(t, pg, types.RunRunning, "")
	b := usageRun(t, pg, types.RunRunning, "")
	now := time.Now()
	for _, id := range []uuid.UUID{a.ID, b.ID} {
		if _, err := pg.ApplyRunUsage(ctx, id, usageRef, measuredUsage(usagePart("overflow", 2, now, 1<<20)), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET usage_overflow = 3 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	ga, _ := pg.GetRun(ctx, a.ID)
	gb, _ := pg.GetRun(ctx, b.ID)
	if ga.Usage == nil || !ga.Usage.Partial {
		t.Errorf("a run with overflow 3 reads %+v, want partial", ga.Usage)
	}
	if gb.Usage == nil || gb.Usage.Partial || gb.Usage.CPUSeconds != 2 || gb.Usage.Source != types.RunUsageSourceCgroup {
		t.Errorf("a run with an instance named overflow reads %+v, want 2 s, cgroup, not partial", gb.Usage)
	}
	if c := usageRun(t, pg, types.RunRunning, ""); func() bool { g, _ := pg.GetRun(ctx, c.ID); return g.Usage != nil }() {
		t.Error("a run with no reading carries usage")
	}
}

// ObserveRunUsage takes a run's one observation: of two racing calls one wins, the aggregates rise by one, and a
// late reading does not owe the run again.
func TestUsageObserve_ExactlyOnce(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunStarting, "")
	if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunStarting, types.RunRunning); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 12.5, time.Now(), 3<<20)), true); err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ids, err := pg.RunsUsageToObserve(ctx, time.Hour, 10); err != nil || len(ids) != 0 {
		t.Fatalf("a run that kept its ref, ended just now: %v, %v; want none yet", ids, err)
	}
	if err := pg.SetSandboxRef(ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if ids, err := pg.RunsUsageToObserve(ctx, time.Hour, 10); err != nil || !slices.Equal(ids, []uuid.UUID{r.ID}) {
		t.Fatalf("a released run: %v, %v; want it listed", ids, err)
	}
	var wg sync.WaitGroup
	took := make(chan bool, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := pg.ObserveRunUsage(ctx, r.ID)
			if err != nil {
				t.Error(err)
			}
			took <- ok
		}()
	}
	wg.Wait()
	close(took)
	n := 0
	for ok := range took {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d calls took the observation, want 1", n)
	}
	if c := aggCount(t, pg, types.RunUsageMetricCPU, "CC2", types.RunUsageSourceCgroup); c != 1 {
		t.Errorf("cpu aggregate count %d, want 1", c)
	}
	if c := aggCount(t, pg, types.RunUsageMetricMemory, "CC2", types.RunUsageSourceCgroup); c != 1 {
		t.Errorf("memory aggregate count %d, want 1", c)
	}
	aggs, _ := pg.RunUsageAggregates(ctx)
	for _, a := range aggs {
		// Buckets count cumulatively against RunUsageCPUBuckets (1, 10, 60, ...): 12.5 s is over 1 s and 10 s, within 60 s and every bound above.
		if a.Metric == types.RunUsageMetricCPU && (a.Sum != 12.5 || len(a.Buckets) != len(types.RunUsageCPUBuckets) || a.Buckets[0] != 0 || a.Buckets[1] != 0 || a.Buckets[2] != 1) {
			t.Errorf("cpu row %+v: want sum 12.5 and the run in the 60 s bucket and above, not the 1 s or 10 s", a)
		}
	}
	// A late reading with the ref back does not owe the run again.
	if err := pg.SetSandboxRef(ctx, r.ID, usageRef); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 13, time.Now().Add(time.Second), 1)), true); err != nil {
		t.Fatal(err)
	}
	if u := readUsage(t, pool, r.ID); u.unobserved || u.observedAt == nil {
		t.Errorf("after a late reading: %+v, want observed and not owed", u)
	}
	if ok, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || ok {
		t.Errorf("a third observe: %v, %v; want it not taken", ok, err)
	}
}

// A run whose readings were never complete, such as one that ended before its first full reading, keeps a zero
// peak: it reads memory_unmeasured, and its observation adds its CPU and nothing to the memory histogram.
func TestUsageObserve_UnmeasuredMemory(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := owedUsageRun(t, pg)
	incomplete := runner.SandboxUsage{Parts: []runner.UsagePart{usagePart("c1", 4, time.Now(), 9<<20)}, Origin: "docker"}
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, incomplete, true); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if g, err := pg.GetRun(ctx, r.ID); err != nil || g.Usage == nil || !g.Usage.MemoryUnmeasured || g.Usage.PeakMemoryBytes != 0 ||
		g.Usage.CPUSeconds != 4 || !g.Usage.Final {
		t.Fatalf("the run reads %+v, %v; want 4 s, final, memory unmeasured", g.Usage, err)
	}
	if ok, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if c := aggCount(t, pg, types.RunUsageMetricCPU, "CC2", types.RunUsageSourceCgroup); c != 1 {
		t.Errorf("cpu aggregate count %d, want 1", c)
	}
	if c := aggCount(t, pg, types.RunUsageMetricMemory, "CC2", types.RunUsageSourceCgroup); c != 0 {
		t.Errorf("memory aggregate count %d, want 0: a zero peak is no measurement", c)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 0 {
		t.Errorf("unmeasured count %d, want 0: the run has a reading", c)
	}
}

// A failure after the flip and before the upsert rolls both back, so the run stays owed and is counted once by the next
// sweep, and a commit is counted and never again.
func TestUsageObserve_CrashBoundary(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunStarting, "")
	if _, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunStarting, types.RunRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunFailed); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSandboxRef(ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	restore := store.SetAfterUsageFlip(func() error { return errors.New("crash before commit") })
	ok, err := pg.ObserveRunUsage(ctx, r.ID)
	restore()
	if err == nil || ok {
		t.Fatalf("the crashed observe: %v, %v; want an error", ok, err)
	}
	if u := readUsage(t, pool, r.ID); !u.unobserved || u.observedAt != nil {
		t.Errorf("after the rolled-back observe: %+v, want still owed", u)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 0 {
		t.Errorf("unmeasured %d after a rollback, want 0", c)
	}
	if ids, _ := pg.RunsUsageToObserve(ctx, time.Hour, 10); !slices.Equal(ids, []uuid.UUID{r.ID}) {
		t.Fatalf("the next sweep lists %v, want the run", ids)
	}
	if ok, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || !ok {
		t.Fatalf("the next sweep: %v, %v", ok, err)
	}
	if ids, _ := pg.RunsUsageToObserve(ctx, time.Hour, 10); len(ids) != 0 {
		t.Errorf("after the commit the sweep lists %v, want none", ids)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 1 {
		t.Errorf("unmeasured %d, want 1", c)
	}
}

// Only the STARTING to RUNNING move owes a run its observation, in the same statement.
func TestRunUsageOwed_SetByRunningCAS(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for _, c := range []struct {
		name     string
		from, to types.RunState
		owed     bool
	}{
		{"starting to running", types.RunStarting, types.RunRunning, true},
		{"waiting to running", types.RunWaiting, types.RunRunning, false},
		{"starting to killed", types.RunStarting, types.RunKilled, false},
		{"running to stopped", types.RunRunning, types.RunStopped, false},
	} {
		r := usageRun(t, pg, c.from, "")
		if ok, err := pg.UpdateRunStateIf(ctx, r.ID, c.from, c.to); err != nil || !ok {
			t.Fatalf("%s: %v, %v", c.name, ok, err)
		}
		if u := readUsage(t, pool, r.ID); u.unobserved != c.owed {
			t.Errorf("%s: usage_unobserved %v, want %v", c.name, u.unobserved, c.owed)
		}
	}
}

// A run that reached RUNNING and was never sampled, then ended as reconcile would end it, is counted as unmeasured
// exactly once.
func TestRunUsageOwed_CrashAfterRunningUnsampled(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunStarting, "")
	for _, to := range []types.RunState{types.RunRunning, types.RunFailed} {
		from := types.RunStarting
		if to == types.RunFailed {
			from = types.RunRunning
		}
		if ok, err := pg.UpdateRunStateIf(ctx, r.ID, from, to); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if err := pg.SetSandboxRef(ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		ids, err := pg.RunsUsageToObserve(ctx, time.Hour, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if _, err := pg.ObserveRunUsage(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if want := i == 0; (len(ids) == 1) != want {
			t.Fatalf("sweep %d listed %v", i, ids)
		}
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 1 {
		t.Errorf("unmeasured %d, want 1", c)
	}
}

// A run that ends without reaching RUNNING is never owed or counted, whether it was starting or queued.
func TestRunUsageOwed_NeverRunningTerminal(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	starting := usageRun(t, pg, types.RunStarting, "")
	if ok, err := pg.UpdateRunStateIf(ctx, starting.ID, types.RunStarting, types.RunKilled); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p := queuePool(t, pg)
	queued, err := enqueue(t, pg, p, "bob", time.Now().UTC(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.UpdateRunStateIf(ctx, queued.ID, types.RunQueued, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, id := range []uuid.UUID{starting.ID, queued.ID} {
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = '' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if u := readUsage(t, pool, id); u.unobserved {
			t.Errorf("run %s never ran and is owed", id)
		}
	}
	if ids, err := pg.RunsUsageToObserve(ctx, 0, 10); err != nil || len(ids) != 0 {
		t.Errorf("the sweep lists %v, %v; want none", ids, err)
	}
}

// Every statement in this package that sets an agent run's state is one of the writers that cannot move a run from
// STARTING to RUNNING, or sets usage_unobserved with the state. A new writer that could must set the bit, or the
// run is never counted.
func TestRunUsageOwed_EveryRunningWriterSetsIt(t *testing.T) {
	update := regexp.MustCompile(`UPDATE\s+agent_runs\b(?:\s+\w+)?\s+SET\b([^` + "`" + `]*)`)
	setsState := regexp.MustCompile(`(^|[\s,])state\s*=\s*(\$\d+|'[A-Z_]+')`)
	// A writer that also sets one of these is an end or a requeue or an admission: it never makes a run RUNNING.
	other := regexp.MustCompile(`ended_at\s*=|admitted_at\s*=|status_detail\s*=`)
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range update.FindAllStringSubmatch(string(b), -1) {
			sets, _, _ := strings.Cut(m[1], "WHERE")
			if !setsState.MatchString(sets) {
				continue
			}
			found++
			if strings.Contains(m[1], "usage_unobserved") || other.MatchString(sets) {
				continue
			}
			t.Errorf("%s: an UPDATE of agent_runs sets state and neither usage_unobserved nor an end/admission column: %.120q", f.Name(), m[0])
		}
	}
	if found < 10 {
		t.Fatalf("the scan found %d state writers; it is not reading the store", found)
	}
}

// The migration applies twice, and its checks refuse a negative figure and an unknown source.
func TestMigration0457_RunUsage(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	execMigrationFile(t, pool, "0457_agent_runs_usage.sql")
	pg := store.NewPG(pool)
	r := usageRun(t, pg, types.RunRunning, "")
	for _, q := range []string{
		`UPDATE agent_runs SET usage_cpu_seconds = -1 WHERE id = $1`,
		`UPDATE agent_runs SET usage_peak_memory_bytes = -1 WHERE id = $1`,
		`UPDATE agent_runs SET usage_overflow = -1 WHERE id = $1`,
		`UPDATE agent_runs SET usage_source = 'guess' WHERE id = $1`,
	} {
		if _, err := pool.Exec(ctx, q, r.ID); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET usage_source = 'reserved', usage_cpu_seconds = 0 WHERE id = $1`, r.ID); err != nil {
		t.Errorf("a reserved source was refused: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO run_usage_aggregates (metric, confinement_class, source) VALUES ('cpu', 'CC9', 'cgroup')`,
		`INSERT INTO run_usage_aggregates (metric, confinement_class, source) VALUES ('cpu', 'CC1', 'guess')`,
		`INSERT INTO run_usage_aggregates (metric, confinement_class, source) VALUES ('other', 'CC1', 'cgroup')`,
		`INSERT INTO run_usage_aggregates (metric, confinement_class, source, sum) VALUES ('cpu', 'CC1', 'cgroup', -1)`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
}

// A reading with a part past the accepted range, or one that would take the run past its range, writes nothing and
// leaves the run's observation as it was; an ordinary reading and observation of another run still succeed, and the
// database refuses an infinite figure outright.
func TestApplyRunUsage_OutOfRangeWritesNothing(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	bad := usageRun(t, pg, types.RunRunning, "")
	if ok, err := pg.ApplyRunUsage(ctx, bad.ID, usageRef, measuredUsage(usagePart("c1", 1e300, time.Now(), 1<<20)), true); err != nil || ok {
		t.Fatalf("a part past the range: applied %v, %v; want not applied", ok, err)
	}
	if u := readUsage(t, pool, bad.ID); u.cpu != nil || u.source != nil || u.final {
		t.Errorf("a refused reading wrote %+v", u)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET usage_cpu_seconds = 'Infinity' WHERE id = $1`, bad.ID); err == nil {
		t.Error("the database accepted an infinite CPU figure")
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET usage_cpu_seconds = 1e14, usage_peak_memory_bytes = 1, usage_source = 'cgroup', usage_unobserved = true WHERE id = $1`, bad.ID); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSandboxRef(ctx, bad.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ObserveRunUsage(ctx, bad.ID); err != nil {
		t.Fatalf("a stored figure past the range wedged the observation: %v", err)
	}
	if n := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); n != 1 {
		t.Errorf("the out-of-range run counts as unmeasured %d times, want 1", n)
	}
	ok := usageRun(t, pg, types.RunRunning, "")
	if applied, err := pg.ApplyRunUsage(ctx, ok.ID, usageRef, measuredUsage(usagePart("c1", 7, time.Now(), 1<<20)), true); err != nil || !applied {
		t.Fatalf("an ordinary run after: applied %v, %v", applied, err)
	}
}

// An empty or refused teardown reading never makes an earlier reading final; a valid one does. After the run's
// observation, and after its final reading, a late tick changes nothing, so the run's figures stay those the histograms
// counted.
func TestApplyRunUsage_FinalAndLateTick(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	now := time.Now()
	r := owedUsageRun(t, pg)
	if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 4, now.Add(-time.Minute), 1<<20)), false); err != nil {
		t.Fatal(err)
	}
	for name, empty := range map[string]runner.SandboxUsage{
		"no parts":     measuredUsage(),
		"refused part": measuredUsage(usagePart("a b", 9, now, 1<<30)),
		"older time":   measuredUsage(usagePart("c1", 9, now.Add(-time.Hour), 1<<30)),
		"before start": measuredUsage(runner.UsagePart{Instance: "r", CPUCores: new(float64), Window: time.Second, At: r.CreatedAt.Add(-time.Hour), WorkingSetBytes: 1 << 30}),
	} {
		if _, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, empty, true); err != nil {
			t.Fatal(name, err)
		}
		if u := readUsage(t, pool, r.ID); u.final || u.cpu == nil || *u.cpu != 4 {
			t.Errorf("%s: after an unusable teardown read = %+v, want cpu 4 and not final", name, u)
		}
	}
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 6, now, 2<<20)), true); err != nil || !ok {
		t.Fatalf("the valid teardown read: %v, %v", ok, err)
	}
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 8, now.Add(time.Second), 9<<20)), false); err != nil || ok {
		t.Errorf("a tick after the final reading: applied %v, %v; want not applied", ok, err)
	}
	if took, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || !took {
		t.Fatal(took, err)
	}
	// The ref is still held, so only the observed fence stops this.
	if ok, err := pg.ApplyRunUsage(ctx, r.ID, usageRef, measuredUsage(usagePart("c1", 99, now.Add(2*time.Second), 9<<20)), true); err != nil || ok {
		t.Errorf("a reading after the observation: applied %v, %v; want not applied", ok, err)
	}
	u := readUsage(t, pool, r.ID)
	if u.cpu == nil || *u.cpu != 6 || u.peak == nil || *u.peak != 2<<20 || !u.final {
		t.Errorf("the run's figures = %+v, want cpu 6, peak 2 MiB, final", u)
	}
	if n := aggCount(t, pg, types.RunUsageMetricCPU, "CC2", types.RunUsageSourceCgroup); n != 1 {
		t.Errorf("histogram count = %d, want 1: the one observation", n)
	}
}

// An ordinary run with more instances than a reply may carry, as a runner sends it (cut to 64, the rest omitted), and
// an unrelated run: through the wire check and the store, the big run reads partial on the run and counts once in the
// fleet's partial series, the other run does neither, and both are observed.
func TestApplyRunUsage_OmittedInstancesReachPartial(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	now := time.Now()
	big, other := owedUsageRun(t, pg), owedUsageRun(t, pg)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = 'runner:r1/other' WHERE id = $1`, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = 'runner:r1/big' WHERE id = $1`, big.ID); err != nil {
		t.Fatal(err)
	}
	parts := make([]runner.UsagePart, 70)
	for i := range parts {
		parts[i] = usagePart(fmt.Sprintf("i%d", i), 1, now, 1<<20)
	}
	reply := runnerwire.UsageToWire(map[string]runner.SandboxUsage{
		"runner:r1/big":   {Complete: true, Parts: parts},
		"runner:r1/other": {Complete: true, Parts: []runner.UsagePart{usagePart("c", 2, now, 1<<20)}},
	})
	got, err := reply.Check([]string{"runner:r1/big", "runner:r1/other"}, now)
	if err != nil {
		t.Fatal(err)
	}
	for ref, id := range map[string]uuid.UUID{"runner:r1/big": big.ID, "runner:r1/other": other.ID} {
		r := got[ref]
		r.Origin = "runner:r1" // what the remote substrate sets after the check
		got[ref] = r
		if ok, err := pg.ApplyRunUsage(ctx, id, ref, got[ref], true); err != nil || !ok {
			t.Fatalf("%s: applied %v, %v", ref, ok, err)
		}
		if err := pg.SetSandboxRef(ctx, id, ""); err != nil {
			t.Fatal(err)
		}
		if took, err := pg.ObserveRunUsage(ctx, id); err != nil || !took {
			t.Fatalf("%s: observed %v, %v", ref, took, err)
		}
	}
	if b, _ := pg.GetRun(ctx, big.ID); b.Usage == nil || !b.Usage.Partial || b.Usage.CPUSeconds != 64 {
		t.Errorf("the oversized run's usage = %+v, want partial with the 64 instances that were counted", b.Usage)
	}
	if o, _ := pg.GetRun(ctx, other.ID); o.Usage == nil || o.Usage.Partial || o.Usage.CPUSeconds != 2 {
		t.Errorf("the unrelated run's usage = %+v, want 2 CPU seconds and not partial", o.Usage)
	}
	if n := aggCount(t, pg, types.RunUsageMetricPartial, "CC2", ""); n != 1 {
		t.Errorf("partial runs in the fleet = %d, want 1", n)
	}
	if n := aggCount(t, pg, types.RunUsageMetricCPU, "CC2", types.RunUsageSourceRunner); n != 2 {
		t.Errorf("observed runs = %d, want 2", n)
	}
}

// A run that ends with no reading at all is marked final and nothing else: its source, CPU, peak and sampled time
// stay NULL, it is served as memory_unmeasured and final with no figure, and its one observation counts it as
// unmeasured, never as a CPU sample.
func TestMarkRunUsageNoReading_FinishedWithNoRead(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := owedUsageRun(t, pg)
	if ok, err := pg.MarkRunUsageNoReading(ctx, r.ID, usageRef); err != nil || !ok {
		t.Fatalf("mark = %v, %v; want written", ok, err)
	}
	if ok, err := pg.MarkRunUsageNoReading(ctx, r.ID, usageRef); err != nil || ok {
		t.Errorf("a second mark = %v, %v; want nothing written", ok, err)
	}
	if u := readUsage(t, pool, r.ID); !u.final || u.cpu != nil || u.peak != nil || u.source != nil || u.sampledAt != nil || u.counters != 0 {
		t.Errorf("row = %+v, want only usage_final set", u)
	}
	g, err := pg.GetRun(ctx, r.ID)
	if err != nil || g.Usage == nil || !g.Usage.Final || !g.Usage.MemoryUnmeasured || g.Usage.Source != "" {
		t.Fatalf("run reads %+v, %v; want final and memory_unmeasured, no source", g.Usage, err)
	}
	if b, _ := json.Marshal(g.Usage); string(b) != `{"final":true,"memory_unmeasured":true}` {
		t.Errorf("served %s, want exactly final and memory_unmeasured", b)
	}
	if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := pg.SetSandboxRef(ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if took, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || !took {
		t.Fatal(took, err)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 1 {
		t.Errorf("unmeasured count %d, want 1", c)
	}
	for _, m := range []string{types.RunUsageMetricCPU, types.RunUsageMetricMemory} {
		if c := aggCount(t, pg, m, "CC2", types.RunUsageSourceCgroup); c != 0 {
			t.Errorf("%s count %d, want 0: no reading is no CPU sample", m, c)
		}
	}
}

// A run that holds a reading is never replaced by the mark: a CPU-only sample keeps its source, figures and time, and a
// measured run keeps its peak. A late measured reading replaces the mark.
func TestMarkRunUsageNoReading_NeverReplacesAReading(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	now := time.Now()

	cpuOnly := owedUsageRun(t, pg)
	incomplete := runner.SandboxUsage{Parts: []runner.UsagePart{usagePart("c1", 4, now, 9<<20)}, Origin: "docker"}
	if ok, err := pg.ApplyRunUsage(ctx, cpuOnly.ID, usageRef, incomplete, false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := pg.MarkRunUsageNoReading(ctx, cpuOnly.ID, usageRef); err != nil || ok {
		t.Errorf("mark on a CPU-only run = %v, %v; want nothing written", ok, err)
	}
	if g, _ := pg.GetRun(ctx, cpuOnly.ID); g.Usage == nil || g.Usage.Source != types.RunUsageSourceCgroup || g.Usage.CPUSeconds != 4 || g.Usage.Final || !g.Usage.MemoryUnmeasured {
		t.Errorf("CPU-only run reads %+v, want its source, 4 s, not final, memory unmeasured", g.Usage)
	}

	measured := owedUsageRun(t, pg)
	if ok, err := pg.ApplyRunUsage(ctx, measured.ID, usageRef, measuredUsage(usagePart("c1", 6, now, 2<<20)), false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := pg.MarkRunUsageNoReading(ctx, measured.ID, usageRef); err != nil || ok {
		t.Errorf("mark on a measured run = %v, %v; want nothing written", ok, err)
	}
	if g, _ := pg.GetRun(ctx, measured.ID); g.Usage == nil || g.Usage.PeakMemoryBytes != 2<<20 || g.Usage.Final {
		t.Errorf("measured run reads %+v, want its peak and not final", g.Usage)
	}

	late := owedUsageRun(t, pg)
	if ok, err := pg.MarkRunUsageNoReading(ctx, late.ID, usageRef); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := pg.ApplyRunUsage(ctx, late.ID, usageRef, measuredUsage(usagePart("c1", 3, now, 5<<20)), true); err != nil || !ok {
		t.Fatalf("a late teardown reading after the mark = %v, %v; want written", ok, err)
	}
	if g, _ := pg.GetRun(ctx, late.ID); g.Usage == nil || g.Usage.Source != types.RunUsageSourceCgroup || g.Usage.PeakMemoryBytes != 5<<20 || !g.Usage.Final {
		t.Errorf("late run reads %+v, want the measured figures", g.Usage)
	}
	// A tick after the mark is refused, as after any final flag, so poll and teardown cannot add a CPU sample to a run counted unmeasured.
	marked := owedUsageRun(t, pg)
	if _, err := pg.MarkRunUsageNoReading(ctx, marked.ID, usageRef); err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.ApplyRunUsage(ctx, marked.ID, usageRef, measuredUsage(usagePart("c1", 2, now, 1<<20)), false); err != nil || ok {
		t.Errorf("a tick after the mark = %v, %v; want not applied", ok, err)
	}
}

// The mark is written only where a run held a sandbox of the ref given, and never for a macOS VM run, whose absent cases
// are documented; a run that ended before it had a sandbox, a reassigned ref and an unknown run write nothing.
func TestMarkRunUsageNoReading_OnlyWhereASandboxWasHeld(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)

	mac := usageRun(t, pg, types.RunRunning, types.MachineMacOSVM)
	if ok, err := pg.MarkRunUsageNoReading(ctx, mac.ID, usageRef); err != nil || ok {
		t.Errorf("mark on a macOS VM run = %v, %v; want nothing written", ok, err)
	}
	if g, _ := pg.GetRun(ctx, mac.ID); g.Usage != nil {
		t.Errorf("macOS VM run reads %+v, want none", g.Usage)
	}

	never, err := pg.CreateRun(ctx, newRun(types.RunStopped)) // stopped before a sandbox was acquired: no ref
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.MarkRunUsageNoReading(ctx, never.ID, usageRef); err != nil || ok {
		t.Errorf("mark on a run with no sandbox = %v, %v; want nothing written", ok, err)
	}
	if g, _ := pg.GetRun(ctx, never.ID); g.Usage != nil {
		t.Errorf("run with no sandbox reads %+v, want none", g.Usage)
	}

	held := usageRun(t, pg, types.RunRunning, "")
	if ok, err := pg.MarkRunUsageNoReading(ctx, held.ID, "an-old-ref"); err != nil || ok {
		t.Errorf("mark with a ref the run no longer holds = %v, %v; want nothing written", ok, err)
	}
	if _, err := pg.MarkRunUsageNoReading(ctx, uuid.New(), usageRef); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("mark on an unknown run = %v, want ErrNotFound", err)
	}
}

// A run observed before its teardown (a kept sandbox past the settle time) and then marked still counts once: the mark
// is no second observation, the aggregates do not move, and the run reads as marked.
func TestMarkRunUsageNoReading_ObservedBeforeTeardownCountsOnce(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	r := owedUsageRun(t, pg)
	if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if took, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || !took {
		t.Fatal(took, err)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 1 {
		t.Fatalf("unmeasured count %d after the observation, want 1", c)
	}
	if ok, err := pg.MarkRunUsageNoReading(ctx, r.ID, usageRef); err != nil || !ok {
		t.Fatalf("mark after the observation = %v, %v; want written", ok, err)
	}
	if took, err := pg.ObserveRunUsage(ctx, r.ID); err != nil || took {
		t.Errorf("a second observation = %v, %v; want not taken", took, err)
	}
	if c := aggCount(t, pg, types.RunUsageMetricUnmeasured, "CC2", ""); c != 1 {
		t.Errorf("unmeasured count %d after the mark, want 1", c)
	}
	if g, _ := pg.GetRun(ctx, r.ID); g.Usage == nil || !g.Usage.Final || !g.Usage.MemoryUnmeasured {
		t.Errorf("run reads %+v, want the mark", g.Usage)
	}
}

// MarkEndedRunUsageNoReading marks a terminal run of the server's own that holds no reading, once, and leaves alone a
// run still going, a run on a substrate the caller does not know to report (none known, or another), a run that holds a
// reading or is final, a macOS VM run and a remote runner's run.
func TestMarkEndedRunUsageNoReading_Eligibility(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	end := func(r types.AgentRun) {
		t.Helper()
		if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, types.RunStopped); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}

	docker := []string{"docker"} // the substrates the caller knows report
	live := owedUsageRun(t, pg)
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, live.ID, docker); err != nil || ok {
		t.Errorf("a run still going = %v, %v; want nothing written", ok, err)
	}

	ended := owedUsageRun(t, pg)
	end(ended)
	for name, readable := range map[string][]string{"no substrate known": nil, "another substrate known": {"k8s"}} {
		if ok, err := pg.MarkEndedRunUsageNoReading(ctx, ended.ID, readable); err != nil || ok {
			t.Errorf("%s = %v, %v; want nothing written", name, ok, err)
		}
	}
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, ended.ID, docker); err != nil || !ok {
		t.Fatalf("an ended run with no reading = %v, %v; want written", ok, err)
	}
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, ended.ID, docker); err != nil || ok {
		t.Errorf("a second mark = %v, %v; want nothing written", ok, err)
	}
	if u := readUsage(t, pool, ended.ID); !u.final || u.cpu != nil || u.peak != nil || u.source != nil || u.sampledAt != nil {
		t.Errorf("row = %+v, want only usage_final set", u)
	}

	read := owedUsageRun(t, pg)
	if ok, err := pg.ApplyRunUsage(ctx, read.ID, usageRef, measuredUsage(usagePart("c1", 6, time.Now(), 2<<20)), false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	end(read)
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, read.ID, docker); err != nil || ok {
		t.Errorf("an ended run with a reading = %v, %v; want nothing written", ok, err)
	}

	mac := usageRun(t, pg, types.RunRunning, types.MachineMacOSVM)
	end(mac)
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, mac.ID, docker); err != nil || ok {
		t.Errorf("a macOS VM run = %v, %v; want nothing written", ok, err)
	}

	remote := owedUsageRun(t, pg)
	end(remote)
	rn, err := pg.CreateRunner(ctx, newRunner("usage-owner"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET runner_id = $2 WHERE id = $1`, remote.ID, rn.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.MarkEndedRunUsageNoReading(ctx, remote.ID, docker); err != nil || ok {
		t.Errorf("a remote runner's run = %v, %v; want nothing written", ok, err)
	}
}
