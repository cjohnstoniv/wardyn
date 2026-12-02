// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The usage read comes before the lock and hold checks, and the lines from lockLost to StopSandbox hold nothing of
// usage: a slow read can only make the checks say no, and the checks stay beside the stop.
func TestRunUsage_TeardownSampleBeforeLockAndHold(t *testing.T) {
	b, err := os.ReadFile("run_terminal_effects.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	sample := strings.Index(src, "s.teardownUsageSample(")
	lock := strings.Index(src, "lost := stops && lockLost(tctx)")
	stop := strings.Index(src, "s.cfg.Runner.StopSandbox(tctx, ref)")
	if sample < 0 || lock < 0 || stop < 0 || sample > lock || lock > stop {
		t.Fatalf("order: sample %d, lock check %d, stop %d; want the sample first", sample, lock, stop)
	}
	if between := src[lock:stop]; strings.Contains(strings.ToLower(between), "usage") {
		t.Errorf("usage code sits between the lock check and the stop: %q", between)
	}
	for _, want := range []string{"passed := stops && !lost && holdPassed(tctx)", "if stops && !lost && !passed {"} {
		if !strings.Contains(src[lock:stop+100], want) {
			t.Errorf("run_terminal_effects.go lost %q between the lock check and the stop", want)
		}
	}
	if w := strings.Index(src, "s.settleRunUsage("); w < stop {
		t.Errorf("the usage write (%d) is not after the stop (%d)", w, stop)
	}
}

// An AgentRun carries usage with the CPU rounded to a millisecond, and a run with no reading carries none.
func TestRunJSON_Usage(t *testing.T) {
	r := types.AgentRun{Usage: &types.RunUsage{CPUSeconds: 0.40000000012, PeakMemoryBytes: 1 << 30, Source: types.RunUsageSourceCgroup,
		SampledAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Final: true}}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Usage["cpu_seconds"] != 0.4 || got.Usage["peak_memory_bytes"] != float64(1<<30) || got.Usage["source"] != "cgroup" ||
		got.Usage["final"] != true || got.Usage["sampled_at"] != "2026-12-01T12:00:00Z" {
		t.Errorf("usage = %v", got.Usage)
	}
	if _, ok := got.Usage["partial"]; ok {
		t.Error("partial is shown on a run that is not partial")
	}
	if b, _ := json.Marshal(types.AgentRun{}); strings.Contains(string(b), `"usage"`) {
		t.Errorf("a run with no reading carries usage: %s", b)
	}
}

// The upgrade row names the usage default only while it is on.
func TestDefaultsChanged_RunUsage(t *testing.T) {
	t.Setenv(envIdentityNarrowing, identityNarrowingAudit)
	for _, c := range []struct {
		name string
		off  bool
		want bool
	}{{"on by default", false, true}, {"off", true, false}} {
		f := &upgradeFake{restricted: map[string]map[string]bool{}, origin: store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.10"}}
		if got := rowShows(rowDetail(t, Config{Store: f, RunUsageOff: c.off}, types.SiteConfig{}), "run_usage"); got != c.want {
			t.Errorf("%s: run_usage shown = %v, want %v", c.name, got, c.want)
		}
	}
}
