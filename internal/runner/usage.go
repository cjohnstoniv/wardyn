// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"time"
)

// UsageSampler is an OPTIONAL Runner capability: what each sandbox has used so far, read from the substrate
// outside the sandbox, never by running anything in it. A ref missing from the result has no reading.
type UsageSampler interface {
	SampleUsage(ctx context.Context, refs []string) (map[string]SandboxUsage, error)
}

// SandboxUsage is one reading of one run's sandbox: one part per container or pod instance found for it.
// Complete is false when the substrate knows an instance of the run it could not read; such a reading adds
// CPU for the parts present but never raises the peak. Origin is the substrate's name, set by the orchestrator.
// Reserved marks a figure of what the sandbox held, not what it used (a macOS VM run); such a reading has
// exactly one part.
type SandboxUsage struct {
	Parts    []UsagePart
	Complete bool
	Origin   string
	Reserved bool
	// Omitted is how many instances the reading left out to stay in bounds (a runner's reply is cut to 64 per ref).
	// It makes the run's usage partial and the reading incomplete.
	Omitted int
}

// UsagePart is one instance. Exactly one of CPUSecondsTotal (a cumulative counter) and CPUCores (a rate averaged
// over Window ending at At) is set; a part with both or neither is refused.
type UsagePart struct {
	Instance        string // Docker: container id; Kubernetes: "<namespace>/<pod>/<container>"
	CPUSecondsTotal *float64
	CPUCores        *float64
	Window          time.Duration
	At              time.Time
	WorkingSetBytes int64
}
