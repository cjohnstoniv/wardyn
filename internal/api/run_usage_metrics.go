// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runUsageTickBuckets are wardyn_run_usage_tick_seconds' upper bounds, in seconds.
var runUsageTickBuckets = []float64{0.1, 0.5, 1, 5, 15, 30, 60}

// runUsageState is what the usage metrics keep in process: the 15-second read of the aggregate table and the leader's
// own tick histogram. Zero value is ready to use.
type runUsageState struct {
	mu   sync.Mutex
	at   time.Time
	data []types.RunUsageAggregate
	tick tickHistogram
	// reports is, per local substrate (agent_runs.runner_target), whether it has answered a usage read with a real
	// answer: a reading, or a supported answer with none. It starts empty in every process, a new leader's included,
	// so "unknown" is the default; the sweep that marks ended runs with no reading (markEndedRunNoReading) marks only
	// a run on a substrate set here. A remote runner's state is never kept: its runs are marked at their own teardown.
	rmu     sync.Mutex
	reports map[string]bool
}

// setReports records whether the local substrate target answered a usage read.
func (u *runUsageState) setReports(target string, ok bool) {
	u.rmu.Lock()
	defer u.rmu.Unlock()
	if u.reports == nil {
		u.reports = map[string]bool{}
	}
	u.reports[target] = ok
}

// readable lists the local substrates known to report.
func (u *runUsageState) readable() []string {
	u.rmu.Lock()
	defer u.rmu.Unlock()
	var out []string
	for t, ok := range u.reports {
		if ok {
			out = append(out, t)
		}
	}
	return out
}

// tickHistogram is wardyn_run_usage_tick_seconds: how long the leader's usage ticks take, which bounds the real gap
// between two readings.
type tickHistogram struct {
	mu     sync.Mutex
	counts [7]int64
	n      int64
	sum    float64
}

func (h *tickHistogram) observe(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sec := d.Seconds()
	for i, le := range runUsageTickBuckets {
		if sec <= le {
			h.counts[i]++
		}
	}
	h.n++
	h.sum += sec
}

func (h *tickHistogram) write(w io.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprint(w, "# HELP wardyn_run_usage_tick_seconds How long this replica's run usage ticks took (readings and observations); the leader's own, in process, so it is zero elsewhere. The gap between two readings is the larger of 30 s and this.\n"+
		"# TYPE wardyn_run_usage_tick_seconds histogram\n")
	for i, le := range runUsageTickBuckets {
		fmt.Fprintf(w, "wardyn_run_usage_tick_seconds_bucket{le=\"%g\"} %d\n", le, h.counts[i])
	}
	fmt.Fprintf(w, "wardyn_run_usage_tick_seconds_bucket{le=\"+Inf\"} %d\nwardyn_run_usage_tick_seconds_sum %g\nwardyn_run_usage_tick_seconds_count %d\n", h.n, h.sum, h.n)
}

// snapshot is the aggregate table, refreshed at most once per fleetSnapshotTTL (single flight, as the fleet gauges
// are). ok is false when the store keeps none or the read failed.
func (u *runUsageState) snapshot(ctx context.Context, us runUsageStore) ([]types.RunUsageAggregate, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.at.IsZero() && time.Since(u.at) < fleetSnapshotTTL {
		return u.data, true
	}
	data, err := us.RunUsageAggregates(ctx)
	if err != nil {
		u.at = time.Time{}
		return nil, false
	}
	u.at, u.data = time.Now(), data
	return data, true
}

// writeRunUsage appends the run usage families. The four that come from the aggregate table are omitted, never
// written as zero, when it cannot be read, as the fleet gauges are: every replica reports the same cumulative values,
// so aggregate with max().
func (s *Server) writeRunUsage(ctx context.Context, w io.Writer) {
	s.runUsage.tick.write(w)
	us, ok := s.cfg.Store.(runUsageStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, storePingTimeout)
	defer cancel()
	rows, ok := s.runUsage.snapshot(ctx, us)
	if !ok {
		return
	}
	type key struct{ metric, class, source string }
	by := make(map[key]types.RunUsageAggregate, len(rows))
	for _, r := range rows {
		by[key{r.Metric, r.Class, r.Source}] = r
	}
	writeUsageHistogram(w, "wardyn_run_cpu_usage_seconds", "CPU seconds a run's sandbox used, one observation per run after its end, by confinement class and where the reading came from. Aggregate across replicas with max(), never sum().",
		types.RunUsageCPUBuckets, func(class, source string) types.RunUsageAggregate {
			return by[key{types.RunUsageMetricCPU, class, source}]
		})
	writeUsageHistogram(w, "wardyn_run_memory_working_set_peak_bytes", "Peak working-set memory of a run's sandbox, one observation per run after its end, by confinement class and where the reading came from. A run with no complete memory reading is left out. Aggregate across replicas with max(), never sum().",
		types.RunUsageMemoryBuckets, func(class, source string) types.RunUsageAggregate {
			return by[key{types.RunUsageMetricMemory, class, source}]
		})
	writeUsageCounter(w, "wardyn_run_usage_unmeasured_total", "Ended runs with no usage reading, by confinement class. Aggregate across replicas with max(), never sum().",
		func(class string) int64 { return by[key{types.RunUsageMetricUnmeasured, class, ""}].Count })
	writeUsageCounter(w, "wardyn_run_usage_partial_total", "Ended runs whose usage left out instances over the per-run cap, by confinement class. Aggregate across replicas with max(), never sum().",
		func(class string) int64 { return by[key{types.RunUsageMetricPartial, class, ""}].Count })
}

func writeUsageHistogram(w io.Writer, name, help string, bounds []float64, row func(class, source string) types.RunUsageAggregate) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, class := range startClasses {
		for _, source := range types.RunUsageSources {
			a := row(class, source)
			lbl := fmt.Sprintf("confinement_class=%q,source=%q", class, source)
			for i, le := range bounds {
				var c int64
				if i < len(a.Buckets) {
					c = a.Buckets[i]
				}
				fmt.Fprintf(w, "%s_bucket{%s,le=\"%s\"} %d\n", name, lbl, strconv.FormatFloat(le, 'f', -1, 64), c)
			}
			fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_sum{%s} %g\n%s_count{%s} %d\n", name, lbl, a.Count, name, lbl, a.Sum, name, lbl, a.Count)
		}
	}
}

func writeUsageCounter(w io.Writer, name, help string, count func(class string) int64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	for _, class := range startClasses {
		fmt.Fprintf(w, "%s{confinement_class=%q} %d\n", name, class, count(class))
	}
}
