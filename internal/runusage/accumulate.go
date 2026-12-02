// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package runusage folds substrate readings of a run's sandbox into the run's persisted usage state. It is pure:
// the store applies it inside one transaction, so any replica, retry or finalizer gets the same answer from the
// stored state alone.
package runusage

import (
	"regexp"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// MaxInstances bounds the instance counters one run keeps. Keys are never evicted: evicting one would recount
	// that instance's whole total if it came back.
	MaxInstances = 64
	// MaxInstanceKey is the longest instance key, in bytes.
	MaxInstanceKey = 128
	// The ranges a reading may take. They are far past anything a sandbox can do, and small enough that no product or
	// sum of accepted values, over the 64 instances of a run, leaves the range a double and the database's histogram
	// sums hold: a part past them is refused, and a reading that would take the run past MaxRunCPUSeconds is not applied.
	MaxPartCPUSeconds = 1e11
	MaxCPUCores       = 1e6
	MaxRunCPUSeconds  = 1e13
	MaxWorkingSet     = int64(1) << 50
	MaxWindow         = time.Hour
	// SampleInterval is how often the sampler ticks; a rate part's span is capped at twice the larger of this and
	// its window.
	SampleInterval = 30 * time.Second
	// futureSkew is how far past now a part's time may be before it is refused.
	futureSkew = 5 * time.Minute
)

var instanceKey = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)

// ValidInstance reports whether s is an acceptable instance key: 1 to MaxInstanceKey bytes of [A-Za-z0-9._:/-].
func ValidInstance(s string) bool {
	return len(s) > 0 && len(s) <= MaxInstanceKey && instanceKey.MatchString(s)
}

// ValidPart reports whether p has exactly one of a counter and a rate, non-negative values within the Max ranges, a
// usable key and a time.
func ValidPart(p runner.UsagePart) bool {
	if (p.CPUSecondsTotal == nil) == (p.CPUCores == nil) || p.At.IsZero() || p.Window < 0 || p.Window > MaxWindow || p.WorkingSetBytes < 0 || p.WorkingSetBytes > MaxWorkingSet {
		return false
	}
	for f, limit := range map[*float64]float64{p.CPUSecondsTotal: MaxPartCPUSeconds, p.CPUCores: MaxCPUCores} {
		if f != nil && !(*f >= 0 && *f <= limit) { // false for NaN too
			return false
		}
	}
	return ValidInstance(p.Instance)
}

// ReservedShapeOK reports whether r is a well-formed reserved reading: exactly one complete cumulative-counter part.
func ReservedShapeOK(r runner.SandboxUsage) bool {
	return len(r.Parts) == 1 && r.Complete && r.Parts[0].CPUSecondsTotal != nil && r.Parts[0].CPUCores == nil
}

// SourceOf derives a reading's source: reserved whatever the origin, runner for a remote substrate, otherwise
// cgroup for counter parts and metrics_api for rate parts. The runner's own words never choose it.
func SourceOf(r runner.SandboxUsage) string {
	switch {
	case r.Reserved:
		return types.RunUsageSourceReserved
	case strings.HasPrefix(r.Origin, substrate.RemotePrefix):
		return types.RunUsageSourceRunner
	case len(r.Parts) > 0 && r.Parts[0].CPUCores != nil:
		return types.RunUsageSourceMetricsAPI
	}
	return types.RunUsageSourceCgroup
}

// Apply folds one reading into a run's persisted usage state and returns the new state; it never lowers CPU,
// the peak or SampledAt, and a part not newer than its instance's stored At adds nothing. st is not modified.
// A reading that would take the run past MaxRunCPUSeconds changes nothing. A reading whose reserved kind differs from the run's stored source, or a malformed reserved reading, changes
// nothing. A refused part (see ValidPart, a rate part timed at or before runStart, or an instance over the cap)
// counts as an unread instance, as does a repeated instance or a part not newer than its stored one, so the reading
// cannot raise the peak.
func Apply(st types.RunUsageState, r runner.SandboxUsage, runStart, now time.Time, interval time.Duration) types.RunUsageState {
	out, _ := ApplyRead(st, r, runStart, now, interval)
	return out
}

// ApplyRead is Apply and also says whether the reading counts as a read of the run: some part of it added accepted
// data, or repeated a stored part's time exactly (a retried reading). A reading whose parts all predate the run's
// start, are older than what is stored, are refused, or that was rolled back by MaxRunCPUSeconds is not one, so a
// teardown that is no such read cannot make an earlier reading final.
func ApplyRead(st types.RunUsageState, r runner.SandboxUsage, runStart, now time.Time, interval time.Duration) (types.RunUsageState, bool) {
	if st.Source != "" && (st.Source == types.RunUsageSourceReserved) != r.Reserved {
		return st, false
	}
	if r.Reserved && !ReservedShapeOK(r) {
		return st, false
	}
	out := st
	out.Counters = make(map[string]types.RunUsageCounter, len(st.Counters)+len(r.Parts))
	for k, v := range st.Counters {
		out.Counters[k] = v
	}
	complete, fresh, repeated := r.Complete && r.Omitted == 0, 0, 0
	out.Overflow += int64(max(r.Omitted, 0))
	var ws int64
	var latest time.Time
	named := make(map[string]bool, len(r.Parts))
	for _, p := range r.Parts {
		if named[p.Instance] { // the same instance twice: the second would be counted again in the peak
			complete = false
			continue
		}
		named[p.Instance] = true
		delta, ok, applied, same := foldPart(&out, p, runStart, now, interval)
		if !ok || !applied { // a part not newer than the stored one is a past figure, so the sum is not of one moment
			complete = false
			if same {
				repeated++
			}
			continue
		}
		ws += p.WorkingSetBytes
		fresh++
		out.CPUSeconds += delta
		if p.At.After(latest) {
			latest = p.At
		}
	}
	if fresh == 0 {
		return out, repeated > 0
	}
	if !(out.CPUSeconds <= MaxRunCPUSeconds) { // false for NaN too: nothing of this reading is kept, its counters included
		return st, false
	}
	if complete {
		out.Peak = max(out.Peak, ws)
	}
	out.SampledAt = latestOf(out.SampledAt, latest)
	if out.Source == "" {
		out.Source = SourceOf(r)
	}
	return out, true
}

// foldPart records one part's counter in out and returns its CPU delta. ok is false for a refused or over-cap part;
// applied is false for a part that is valid but not newer than its stored time, and same then says it is exactly
// that time.
func foldPart(out *types.RunUsageState, p runner.UsagePart, runStart, now time.Time, interval time.Duration) (delta float64, ok, applied, same bool) {
	if !ValidPart(p) || p.At.After(now.Add(futureSkew)) {
		return 0, false, false, false
	}
	prev, seen := out.Counters[p.Instance]
	if seen && !p.At.After(prev.At) {
		return 0, true, false, p.At.Equal(prev.At)
	}
	if !seen && len(out.Counters) >= MaxInstances {
		out.Overflow++
		return 0, false, false, false
	}
	if p.CPUSecondsTotal != nil {
		total := *p.CPUSecondsTotal
		delta = total
		if seen && prev.Total != nil && total >= *prev.Total {
			delta = total - *prev.Total
		}
		out.Counters[p.Instance] = types.RunUsageCounter{Total: &total, At: p.At}
		return max(delta, 0), true, true, false
	}
	w := max(p.Window, time.Second)
	if !p.At.After(runStart) {
		return 0, false, false, false
	}
	span := min(w, p.At.Sub(runStart))
	if seen {
		span = min(p.At.Sub(prev.At), 2*max(w, interval))
	}
	out.Counters[p.Instance] = types.RunUsageCounter{At: p.At}
	return max(*p.CPUCores*span.Seconds(), 0), true, true, false
}

func latestOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
