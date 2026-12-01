// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "time"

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
// a remote runner's own report. Final is true when a reading was written at teardown.
type RunUsage struct {
	CPUSeconds      float64   `json:"cpu_seconds"`
	PeakMemoryBytes int64     `json:"peak_memory_bytes"`
	Source          string    `json:"source"`
	SampledAt       time.Time `json:"sampled_at"`
	Final           bool      `json:"final"`
	Partial         bool      `json:"partial,omitempty"` // instances beyond the per-run cap were not counted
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
