// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"encoding/json"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// sandboxUsage answers sandbox_usage from this runner's own driver, with refs in the driver's own form. The reply is
// keyed by the refs the org asked, and a driver with no sampler answers with no readings.
func (d *Dispatcher) sandboxUsage(ctx context.Context, args json.RawMessage) (any, error) {
	var a runnerwire.SandboxUsageArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	smp, ok := d.cfg.Substrate.(runner.UsageSampler)
	if !ok {
		return runnerwire.SandboxUsageReply{Usage: map[string]runnerwire.UsageRefWire{}}, nil
	}
	outer := make(map[string]string, len(a.Refs)) // the driver's ref -> the ref the org asked
	inner := make([]string, 0, len(a.Refs))
	for _, ref := range a.Refs {
		local, err := d.local(ref)
		if err != nil {
			return nil, err
		}
		outer[local] = ref
		inner = append(inner, local)
	}
	got, err := smp.SampleUsage(ctx, inner)
	if err != nil && len(got) == 0 {
		return nil, err
	}
	// A sampler that fails for some refs but still read others (a macOS VM ref needs no daemon) gives the org those.
	out := make(map[string]runner.SandboxUsage, len(got))
	for local, u := range got {
		if ref, asked := outer[local]; asked {
			out[ref] = u
		}
	}
	return runnerwire.UsageToWire(out), nil
}
