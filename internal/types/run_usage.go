// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"math"
	"time"
)

// Where a run's usage reading came from. A source is derived by the organisation's side, never reported by a
// runner: a reserved figure is never shown as measured, and a remote runner's figures read "runner".
const (
	RunUsageSourceCgroup     = "cgroup"
	RunUsageSourceMetricsAPI = "metrics_api"
	RunUsageSourceRunner     = "runner"
	RunUsageSourceReserved   = "reserved"
)

// RunUsageSources are the four values, in the order the metrics write them.
var RunUsageSources = []string{RunUsageSourceCgroup, RunUsageSourceMetricsAPI, RunUsageSourceRunner, RunUsageSourceReserved}

// RunUsage is what a run's sandbox has used, measured by its substrate from outside it (runner.UsageSampler).
// CPUSeconds is cumulative CPU time; PeakMemoryBytes the highest complete working-set reading. Source "runner" is
// a remote runner's own report. Final is true when a reading was written at teardown. MemoryUnmeasured is true
// when no complete reading had any working set, such as a run that ended before its first full reading: its
// PeakMemoryBytes of 0 is no measurement. A run that ended with no reading at all has only Final and
// MemoryUnmeasured, and is served as exactly those two: no source, cpu_seconds, peak_memory_bytes or sampled_at,
// so no reader takes a missing figure for a zero.
type RunUsage struct {
	CPUSeconds       float64   `json:"cpu_seconds"`
	PeakMemoryBytes  int64     `json:"peak_memory_bytes"`
	Source           string    `json:"source"`
	SampledAt        time.Time `json:"sampled_at"`
	Final            bool      `json:"final"`
	Partial          bool      `json:"partial,omitempty"` // instances beyond the per-run cap were not counted
	MemoryUnmeasured bool      `json:"memory_unmeasured,omitempty"`
}

// MarshalJSON rounds cpu_seconds to a millisecond. The run keeps it unrounded so that many small readings add up
// exactly; only what is served is rounded. A zero peak is served as memory_unmeasured with no peak_memory_bytes,
// so no reader shows it as a measured 0.
func (u RunUsage) MarshalJSON() ([]byte, error) {
	if u.Source == "" { // no reading: the run's end found none (store.PG.MarkRunUsageNoReading)
		return json.Marshal(struct {
			Final            bool `json:"final"`
			MemoryUnmeasured bool `json:"memory_unmeasured"`
		}{u.Final, true})
	}
	type plain RunUsage
	p := plain(u)
	p.CPUSeconds = math.Round(p.CPUSeconds*1000) / 1000
	p.MemoryUnmeasured = p.MemoryUnmeasured || p.PeakMemoryBytes <= 0
	var peak *int64
	if !p.MemoryUnmeasured {
		peak = &p.PeakMemoryBytes
	}
	return json.Marshal(struct {
		plain
		PeakMemoryBytes *int64 `json:"peak_memory_bytes,omitempty"` // shadows plain's
	}{p, peak})
}

// RunUsageCounter is what was last folded in for one instance: its cumulative CPU counter (nil for a rate
// reading) and the time of that reading.
type RunUsageCounter struct {
	Total *float64  `json:"total,omitempty"`
	At    time.Time `json:"at"`
}

// RunUsageState is a run's persisted usage accumulation. It is internal: the API shows RunUsage. CPUSeconds is
// kept unrounded; Overflow counts the instance readings dropped over the per-run cap.
type RunUsageState struct {
	CPUSeconds float64
	Peak       int64
	Source     string
	SampledAt  time.Time
	Final      bool
	Overflow   int64
	Counters   map[string]RunUsageCounter
}

// The usage histograms' bucket upper bounds, which run_usage_aggregates counts against, in order.
var (
	RunUsageCPUBuckets    = []float64{1, 10, 60, 300, 1800, 7200, 28800, 86400}
	RunUsageMemoryBuckets = []float64{1 << 26, 1 << 27, 1 << 28, 1 << 29, 1 << 30, 1 << 31, 1 << 32, 1 << 33, 1 << 34, 1 << 35}
)

// The metric column of run_usage_aggregates.
const (
	RunUsageMetricCPU        = "cpu"
	RunUsageMetricMemory     = "memory"
	RunUsageMetricUnmeasured = "unmeasured"
	RunUsageMetricPartial    = "partial"
)

// RunUsageAggregate is one row of run_usage_aggregates: a metric's cumulative observations for one class and
// source (Source is "" for the two counters, whose Sum and Buckets are unused).
type RunUsageAggregate struct {
	Metric, Class, Source string
	Count                 int64
	Sum                   float64
	Buckets               []int64
}
