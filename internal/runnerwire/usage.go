// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
)

const (
	// UsageMaxRefs is the most refs one sandbox_usage call names.
	UsageMaxRefs = 256
	// usageMaxParts is the most instances one ref's reading may carry.
	usageMaxParts = 64
	// UsageRefsPerCall is how many refs the org asks about in one sandbox_usage call: 32 refs of 64 parts of at
	// most ~300 bytes stay well under the control frame (MaxControlFrame, 1 MiB).
	UsageRefsPerCall = 32
	// usageReplyBudget is the most a reply is allowed to weigh, by the estimate usageWeight, so a request for the
	// 256 refs an older org may send still fits in a frame.
	usageReplyBudget = 800 << 10
	// usageMaxOmitted bounds the omitted count a reply may claim.
	usageMaxOmitted = 1 << 20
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
	// Omitted is how many instances the runner left out of Parts to keep the reply small. A runner that knows
	// nothing of it sends none, and an older org ignores it.
	Omitted int `json:"omitted,omitempty"`
}

// SandboxUsageReply is the answer, keyed by the refs asked.
type SandboxUsageReply struct {
	Usage map[string]UsageRefWire `json:"usage"`
}

// UsageToWire is the runner side: its driver's readings as a reply.
//
// The reply is bounded before it is encoded: each ref keeps at most usageMaxParts parts, the rest counted in Omitted
// and the ref marked incomplete, and once the refs taken so far weigh usageReplyBudget the remaining measured refs, in
// ref order, go with no parts and all of them omitted. A ref marked Reserved is never cut for the budget, whatever its
// parts (still at most usageMaxParts of them); the driver gives it one small counter part and the org refuses any other
// shape. So the budget bounds the measured refs, and the reserved shape the reserved ones, and a reply from a driver
// that follows both cannot outgrow a control frame.
func UsageToWire(in map[string]runner.SandboxUsage) SandboxUsageReply {
	out := SandboxUsageReply{Usage: make(map[string]UsageRefWire, len(in))}
	refs := make([]string, 0, len(in))
	for ref := range in {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	weight := 0
	for _, ref := range refs {
		u := in[ref]
		w := UsageRefWire{Complete: u.Complete, Reserved: u.Reserved, Omitted: max(u.Omitted, 0)}
		keep := u.Parts
		if len(keep) > usageMaxParts {
			keep = keep[:usageMaxParts]
		}
		// A reserved ref is one small counter part and the org refuses a reserved entry that is not exactly that, so
		// it is never cut for the budget: its room is the margin the budget leaves under the frame.
		if weight += usageRefWeight(ref, keep); weight > usageReplyBudget && !u.Reserved {
			keep = nil
		}
		w.Omitted += len(u.Parts) - len(keep)
		w.Complete = w.Complete && w.Omitted == 0
		w.Parts = make([]UsagePartWire, 0, len(keep))
		for _, p := range keep {
			w.Parts = append(w.Parts, UsagePartWire{Instance: p.Instance, CPUSecondsTotal: p.CPUSecondsTotal, CPUCores: p.CPUCores,
				WindowSeconds: p.Window.Seconds(), At: p.At, WorkingSetBytes: p.WorkingSetBytes})
		}
		out.Usage[ref] = w
	}
	return out
}

// usageRefWeight is an upper estimate of a ref's encoded size: its key and the fixed fields, plus each part's
// instance key and its numbers and time.
func usageRefWeight(ref string, parts []runner.UsagePart) int {
	n := len(ref) + 96
	for _, p := range parts {
		n += len(p.Instance) + 200
	}
	return n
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
	if w.Omitted < 0 || w.Omitted > usageMaxOmitted {
		return runner.SandboxUsage{}, errors.New("an omitted count out of range")
	}
	parts := w.Parts
	u := runner.SandboxUsage{Complete: w.Complete && w.Omitted == 0, Reserved: w.Reserved, Omitted: w.Omitted,
		Parts: make([]runner.UsagePart, 0, min(len(parts), usageMaxParts))}
	if len(parts) > usageMaxParts {
		// An untrusted reply may still carry more: the ref is cut to the cap, counts the rest as omitted and is
		// incomplete, so it costs the other refs nothing and cannot raise a peak from part of its instances.
		u.Omitted, u.Complete = u.Omitted+len(parts)-usageMaxParts, false
		parts = parts[:usageMaxParts]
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
