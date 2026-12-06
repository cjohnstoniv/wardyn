// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"testing"
	"time"
)

// A zero peak is no measurement: it is served as memory_unmeasured with no peak_memory_bytes, and a measured peak
// is served as it is, with no flag. Both decode back to the same figures.
func TestRunUsageJSON_UnmeasuredMemory(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name       string
		in         RunUsage
		unmeasured bool
	}{
		{"a run that ended before its first full reading", RunUsage{CPUSeconds: 2, Source: RunUsageSourceMetricsAPI, SampledAt: at, Final: true}, true},
		{"a measured peak", RunUsage{CPUSeconds: 2, PeakMemoryBytes: 9 << 20, Source: RunUsageSourceCgroup, SampledAt: at, Final: true}, false},
	} {
		b, err := json.Marshal(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		peak, hasPeak := got["peak_memory_bytes"]
		flag, hasFlag := got["memory_unmeasured"]
		if tc.unmeasured && (hasPeak || flag != true) {
			t.Errorf("%s: %s, want memory_unmeasured and no peak_memory_bytes", tc.name, b)
		}
		if !tc.unmeasured && (hasFlag || peak != float64(tc.in.PeakMemoryBytes)) {
			t.Errorf("%s: %s, want peak_memory_bytes %d and no memory_unmeasured", tc.name, b, tc.in.PeakMemoryBytes)
		}
		if got["cpu_seconds"] != 2.0 || got["final"] != true || got["source"] != tc.in.Source {
			t.Errorf("%s: %s, the other fields changed", tc.name, b)
		}
		var back RunUsage
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if back.PeakMemoryBytes != tc.in.PeakMemoryBytes || back.MemoryUnmeasured != tc.unmeasured {
			t.Errorf("%s: decoded %+v", tc.name, back)
		}
	}
}

// A run that ended with no reading at all is served as final and memory_unmeasured and nothing else: no source,
// cpu_seconds, peak_memory_bytes or sampled_at, so no reader takes a missing figure for a zero.
func TestRunUsageJSON_NoReading(t *testing.T) {
	b, err := json.Marshal(RunUsage{Final: true, MemoryUnmeasured: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"final":true,"memory_unmeasured":true}` {
		t.Errorf("served %s, want only final and memory_unmeasured", b)
	}
	var back RunUsage
	if err := json.Unmarshal(b, &back); err != nil || !back.Final || !back.MemoryUnmeasured || back.Source != "" || back.CPUSeconds != 0 {
		t.Errorf("decoded %+v, %v", back, err)
	}
}
