// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
)

// sampler answers SampleUsage with a fixed reading and error.
type sampler struct {
	*runnertest.Fake
	got map[string]runner.SandboxUsage
	err error
}

func (s sampler) SampleUsage(context.Context, []string) (map[string]runner.SandboxUsage, error) {
	return s.got, s.err
}

// A sampler that read some refs and failed for the rest gives the org what it read; one that read nothing and failed is
// still an error.
func TestSandboxUsageKeepsReadingsBesideAnError(t *testing.T) {
	runnerID := uuid.NewString()
	cpu := 40.0
	reading := runner.SandboxUsage{Complete: true, Reserved: true, Parts: []runner.UsagePart{{Instance: "reserved:e1", CPUSecondsTotal: &cpu, At: time.Now(), WorkingSetBytes: 1 << 30}}}
	args := func(refs ...string) []byte {
		b, _ := runnerwire.Marshal(runnerwire.SandboxUsageArgs{Refs: refs})
		return b
	}
	for name, tc := range map[string]struct {
		got     map[string]runner.SandboxUsage
		wantErr bool
	}{
		"partial reading and an error": {map[string]runner.SandboxUsage{"mac": reading}, false},
		"no reading and an error":      {nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := newTestDispatcher(Config{RunnerID: runnerID, Substrate: sampler{Fake: runnertest.NewFake(), got: tc.got, err: errors.New("docker: list containers for usage: down")},
				BeforeCreate: func(context.Context, runner.SandboxSpec) error { return nil },
				Created:      func(context.Context, runner.SandboxSpec, string) error { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			prefix := placement.RunnerRefPrefix(runnerID)
			res, err := d.sandboxUsage(context.Background(), args(prefix+"mac", prefix+"box"))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("a failed sampler that read nothing answered %+v", res)
				}
				return
			}
			rep, ok := res.(runnerwire.SandboxUsageReply)
			if err != nil || !ok || len(rep.Usage) != 1 || !rep.Usage[prefix+"mac"].Reserved || len(rep.Usage[prefix+"mac"].Parts) != 1 {
				t.Fatalf("reply %+v %v, want the one reading under the ref that was asked", res, err)
			}
		})
	}
}
