// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"errors"
	"fmt"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
)

const (
	// UsageMaxRefs is the most refs one sandbox_usage call names.
	UsageMaxRefs = 256
	// usageMaxParts is the most instances one ref's reading may carry.
	usageMaxParts = 64
	// usageMaxWorkingSet is the largest working set accepted for one instance: 1 PiB.
	usageMaxWorkingSet = int64(1) << 50
	// usageFutureSkew is how far past the org's clock a part's time may be.
	usageFutureSkew = 5 * time.Minute
)

// SandboxUsageArgs is the request: the refs to read, in the form the org knows them (runner:<id>/<inner>).
type SandboxUsageArgs struct {
	Refs []string `json:"refs"`
}

// Validate refuses an empty or oversized request, or an empty ref.
func (a SandboxUsageArgs) Validate() error {
	if len(a.Refs) == 0 || len(a.Refs) > UsageMaxRefs {
		return Refuse("sandbox_usage takes 1 to %d refs, not %d", UsageMaxRefs, len(a.Refs))
	}
	for _, r := range a.Refs {
		if r == "" {
			return Refuse("sandbox_usage names an empty ref")
		}
	}
	return nil
}

// UsagePartWire is one instance of a reading. A cumulative counter sets CPUSecondsTotal; a Kubernetes-backed
// runner sets CPUCores and WindowSeconds instead.
type UsagePartWire struct {
	Instance        string    `json:"instance"`
	CPUSecondsTotal *float64  `json:"cpu_seconds_total,omitempty"`
	CPUCores        *float64  `json:"cpu_cores,omitempty"`
	WindowSeconds   float64   `json:"window_seconds,omitempty"`
	At              time.Time `json:"at"`
	WorkingSetBytes int64     `json:"working_set_bytes"`
}

// UsageRefWire is one ref's reading. Reserved marks a held figure (a macOS VM), absent meaning measured.
type UsageRefWire struct {
	Complete bool            `json:"complete"`
	Reserved bool            `json:"reserved,omitempty"`
	Parts    []UsagePartWire `json:"parts"`
}

// SandboxUsageReply is the answer, keyed by the refs asked.
type SandboxUsageReply struct {
	Usage map[string]UsageRefWire `json:"usage"`
}

// UsageToWire is the runner side: its driver's readings as a reply.
func UsageToWire(in map[string]runner.SandboxUsage) SandboxUsageReply {
	out := SandboxUsageReply{Usage: make(map[string]UsageRefWire, len(in))}
	for ref, u := range in {
		w := UsageRefWire{Complete: u.Complete, Reserved: u.Reserved, Parts: make([]UsagePartWire, 0, len(u.Parts))}
		for _, p := range u.Parts {
			w.Parts = append(w.Parts, UsagePartWire{Instance: p.Instance, CPUSecondsTotal: p.CPUSecondsTotal, CPUCores: p.CPUCores,
				WindowSeconds: p.Window.Seconds(), At: p.At, WorkingSetBytes: p.WorkingSetBytes})
		}
		out.Usage[ref] = w
	}
	return out
}

// ErrUsageReply is a reply the org refuses whole: the runner's word is not used in part.
var ErrUsageReply = errors.New("runnerwire: refused sandbox_usage reply")

// Check is the org side: it returns the reply's readings, or refuses the whole reply when any of it is outside what
// was asked or what a substrate can honestly report. Origin is left for the caller to set.
func (r SandboxUsageReply) Check(asked []string, now time.Time) (map[string]runner.SandboxUsage, error) {
	want := make(map[string]struct{}, len(asked))
	for _, a := range asked {
		want[a] = struct{}{}
	}
	out := make(map[string]runner.SandboxUsage, len(r.Usage))
	for ref, w := range r.Usage {
		if _, ok := want[ref]; !ok {
			return nil, fmt.Errorf("%w: a ref that was not asked", ErrUsageReply)
		}
		u, err := w.check(now)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUsageReply, err)
		}
		out[ref] = u
	}
	return out, nil
}

func (w UsageRefWire) check(now time.Time) (runner.SandboxUsage, error) {
	parts := w.Parts
	u := runner.SandboxUsage{Complete: w.Complete, Reserved: w.Reserved, Parts: make([]runner.UsagePart, 0, min(len(parts), usageMaxParts))}
	if len(parts) > usageMaxParts {
		// One oversized ref is cut to the cap and marked incomplete, so it costs the other refs nothing and cannot
		// raise a peak from part of its instances.
		parts, u.Complete = parts[:usageMaxParts], false
	}
	named := make(map[string]bool, len(parts))
	for _, p := range parts {
		if named[p.Instance] {
			return u, errors.New("an instance named twice in one reading")
		}
		named[p.Instance] = true
		part := runner.UsagePart{Instance: p.Instance, CPUSecondsTotal: p.CPUSecondsTotal, CPUCores: p.CPUCores,
			Window: time.Duration(p.WindowSeconds * float64(time.Second)), At: p.At, WorkingSetBytes: p.WorkingSetBytes}
		switch {
		case p.WindowSeconds < 0 || p.WindowSeconds > 3600:
			return u, errors.New("a window out of range")
		case !runusage.ValidPart(part):
			return u, errors.New("a part with both or neither CPU field, a value out of range, or a bad instance key")
		case p.WorkingSetBytes > usageMaxWorkingSet:
			return u, errors.New("a working set above 1 PiB")
		case p.At.After(now.Add(usageFutureSkew)):
			return u, errors.New("a time more than 5 minutes ahead")
		}
		u.Parts = append(u.Parts, part)
	}
	if u.Reserved && !runusage.ReservedShapeOK(u) {
		return u, errors.New("a reserved reading that is not one complete counter part")
	}
	return u, nil
}
