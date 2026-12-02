// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func usageSummary(id string, run uuid.UUID, component string) container.Summary {
	return container.Summary{ID: id, Labels: map[string]string{labelManaged: "true", labelRun: run.String(), labelComponent: component}}
}

func seedStats(f *fakeDocker, id string, cpuNs, usage uint64, stats map[string]uint64, read time.Time) {
	f.containers[id] = &createdContainer{name: id}
	f.stats[id] = container.StatsResponse{Read: read, CPUStats: container.CPUStats{CPUUsage: container.CPUUsage{TotalUsage: cpuNs}},
		MemoryStats: container.MemoryStats{Usage: usage, Stats: stats}}
}

// TestSampleUsage_PartPerContainer: every container of the asked run is a part keyed by its id, a container of another
// run is never read, a one-shot helper container is not counted, and the counter is cumulative seconds.
func TestSampleUsage_PartPerContainer(t *testing.T) {
	f := newFakeDocker()
	f.stats = map[string]container.StatsResponse{}
	d := newTestDriver(f)
	run, other := uuid.New(), uuid.New()
	read := time.Now()
	f.listItems = []container.Summary{usageSummary("agent1", run, componentAgent), usageSummary("proxy1", run, componentProxy),
		usageSummary("seed1", run, componentDriveSeed), usageSummary("theirs", other, componentAgent)}
	seedStats(f, "agent1", 2_500_000_000, 300, map[string]uint64{"inactive_file": 100}, read)
	seedStats(f, "proxy1", 500_000_000, 50, nil, read)
	seedStats(f, "seed1", 1, 1, nil, read)
	seedStats(f, "theirs", 9_000_000_000, 9, nil, read)

	got, err := d.SampleUsage(context.Background(), []string{SandboxRef(run)})
	if err != nil {
		t.Fatal(err)
	}
	u, ok := got[SandboxRef(run)]
	if !ok || len(got) != 1 || !u.Complete || len(u.Parts) != 2 {
		t.Fatalf("reading = %+v", got)
	}
	var cpu float64
	var ws int64
	for _, p := range u.Parts {
		cpu += *p.CPUSecondsTotal
		ws += p.WorkingSetBytes
		if p.CPUCores != nil || !p.At.Equal(read) {
			t.Errorf("part %+v: want a counter at the stats read time", p)
		}
	}
	if math.Abs(cpu-3) > 1e-9 || ws != 200+50 {
		t.Errorf("cpu %v working set %d, want 3 s and 250 B", cpu, ws)
	}
}

// TestSampleUsage_WorkingSetV2AndV1: usage less inactive_file on cgroup v2, less total_inactive_file on v1, and never
// negative.
func TestSampleUsage_WorkingSetV2AndV1(t *testing.T) {
	for name, c := range map[string]struct {
		usage uint64
		stats map[string]uint64
		want  int64
	}{
		"v2":       {1000, map[string]uint64{"inactive_file": 400}, 600},
		"v1":       {1000, map[string]uint64{"total_inactive_file": 250}, 750},
		"none":     {1000, nil, 1000},
		"over":     {100, map[string]uint64{"inactive_file": 400}, 0},
		"v2 first": {1000, map[string]uint64{"inactive_file": 400, "total_inactive_file": 900}, 600},
	} {
		f := newFakeDocker()
		f.stats = map[string]container.StatsResponse{}
		d := newTestDriver(f)
		run := uuid.New()
		f.listItems = []container.Summary{usageSummary("c", run, componentAgent)}
		seedStats(f, "c", 1, c.usage, c.stats, time.Now())
		got, err := d.SampleUsage(context.Background(), []string{SandboxRef(run)})
		if err != nil || got[SandboxRef(run)].Parts[0].WorkingSetBytes != c.want {
			t.Errorf("%s: %v, %+v; want %d", name, err, got, c.want)
		}
	}
}

// TestSampleUsage_StatsFailIncomplete: a container whose stats fail leaves the reading incomplete but keeps the
// parts that were read; a run with no readable container has no reading; a listed run nobody asked for is not read.
func TestSampleUsage_StatsFailIncomplete(t *testing.T) {
	f := newFakeDocker()
	f.stats = map[string]container.StatsResponse{}
	d := newTestDriver(f)
	run, dead := uuid.New(), uuid.New()
	f.listItems = []container.Summary{usageSummary("ok", run, componentAgent), usageSummary("bad", run, componentProxy), usageSummary("only", dead, componentAgent)}
	seedStats(f, "ok", 1_000_000_000, 10, nil, time.Now())
	f.containers["bad"] = &createdContainer{name: "bad"} // listed, but the daemon has no stats for it
	f.containers["only"] = &createdContainer{name: "only"}

	got, err := d.SampleUsage(context.Background(), []string{SandboxRef(run), SandboxRef(dead)})
	if err != nil {
		t.Fatal(err)
	}
	if u := got[SandboxRef(run)]; u.Complete || len(u.Parts) != 1 {
		t.Errorf("run = %+v, want one part and Complete false", u)
	}
	if _, ok := got[SandboxRef(dead)]; ok {
		t.Error("a run with no readable container has a reading")
	}
}

// TestLabels_ConfinementClassReserved: the class label comes from the spec's own class whatever spec.Labels says, is
// left off for a spec with no class, and a value that is not CC1 to CC3 is never written.
func TestLabels_ConfinementClassReserved(t *testing.T) {
	d := newTestDriver(newFakeDocker())
	run := uuid.New()
	l := d.specLabels(runner.SandboxSpec{RunID: run, ConfinementClass: types.CC2, Labels: map[string]string{labelConfinementClass: "CC1", "wardyn.agent": "x"}}, componentAgent)
	if l[labelConfinementClass] != "CC2" || l["wardyn.agent"] != "x" || l[labelRun] != run.String() {
		t.Errorf("labels = %v", l)
	}
	if _, ok := d.specLabels(runner.SandboxSpec{RunID: run, Labels: map[string]string{labelConfinementClass: "CC3"}}, componentAgent)[labelConfinementClass]; ok {
		t.Error("a spec with no class carried the label its Labels named")
	}
	if _, ok := d.labels(run, componentProxy, map[string]string{labelConfinementClass: "evil"})[labelConfinementClass]; ok {
		t.Error("a value outside CC1 to CC3 was written")
	}
	if d.labels(run, componentProxy, map[string]string{labelConfinementClass: "CC3"})[labelConfinementClass] != "CC3" {
		t.Error("a proxy replacement lost the class it inherits from the agent's labels")
	}
}
