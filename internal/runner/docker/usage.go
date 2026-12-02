// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

var _ runner.UsageSampler = (*Driver)(nil)

// usageStatsConcurrency bounds the stats reads in flight: each is a daemon round trip.
const usageStatsConcurrency = 16

// usageComponents are the containers of a run that cost host resources while it runs: the agent, its proxy, MCP
// sandboxes and their proxies, and a VM's sidecars. A one-shot prep, probe, seed or pin container is not one.
var usageComponents = []string{componentAgent, componentProxy, componentMCP, componentMCPProxy, componentVMFS, componentVMNet, componentVMTPM}

// SampleUsage is runner.UsageSampler: one part per running container of each asked run, from the daemon's own
// cgroup counters (the cgroup v2 or v1 CPU total, and memory usage less the inactive file cache: the working set),
// and nothing run inside a sandbox. A Linux VM run is its QEMU container, so its host cost is what is read. A run with
// a container whose stats failed is Incomplete: it adds CPU but never raises the peak. A macOS VM ref has no
// reading here.
func (d *Driver) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	lister, ok := d.cli.(containerListerAPI)
	if !ok || len(refs) == 0 {
		return nil, nil
	}
	res, err := lister.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", labelManaged+"=true")})
	if err != nil {
		return nil, fmt.Errorf("docker: list containers for usage: %w", err)
	}
	byRun := map[uuid.UUID][]container.Summary{}
	for _, c := range res.Items {
		runID, perr := uuid.Parse(c.Labels[labelRun])
		if perr != nil || d.otherDeployment(c.Labels) || !slices.Contains(usageComponents, c.Labels[labelComponent]) {
			continue
		}
		byRun[runID] = append(byRun[runID], c)
	}
	runOf := map[string]uuid.UUID{}
	for _, ref := range refs {
		if d.macVMLookup(ref) != nil {
			continue
		}
		if id, err := runIDFromAgentName(ref); err == nil {
			runOf[ref] = id
		}
	}
	sem := make(chan struct{}, usageStatsConcurrency)
	var wg sync.WaitGroup
	readings := map[uuid.UUID]*runner.SandboxUsage{}
	var mu sync.Mutex
	for _, id := range runOf {
		if _, done := readings[id]; done || len(byRun[id]) == 0 {
			continue
		}
		u := &runner.SandboxUsage{Complete: true}
		readings[id] = u
		for _, c := range byRun[id] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				part, ok := d.usagePart(ctx, c.ID)
				mu.Lock()
				defer mu.Unlock()
				if !ok {
					u.Complete = false
					return
				}
				u.Parts = append(u.Parts, part)
			}()
		}
	}
	wg.Wait()
	out := make(map[string]runner.SandboxUsage, len(runOf))
	for ref, id := range runOf {
		if u := readings[id]; u != nil && len(u.Parts) > 0 {
			slices.SortFunc(u.Parts, func(a, b runner.UsagePart) int { return strings.Compare(a.Instance, b.Instance) })
			out[ref] = *u
		}
	}
	return out, nil
}

// usagePart reads one container's counters. ok is false when the read or its decode failed, or the daemon gave no
// time for it.
func (d *Driver) usagePart(ctx context.Context, id string) (runner.UsagePart, bool) {
	res, err := d.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return runner.UsagePart{}, false
	}
	defer res.Body.Close()
	var st container.StatsResponse
	if json.NewDecoder(res.Body).Decode(&st) != nil || st.Read.IsZero() {
		return runner.UsagePart{}, false
	}
	cpu := float64(st.CPUStats.CPUUsage.TotalUsage) / float64(time.Second)
	return runner.UsagePart{Instance: id, CPUSecondsTotal: &cpu, At: st.Read, WorkingSetBytes: workingSet(st.MemoryStats)}, true
}

// workingSet is memory usage less the inactive file cache: "inactive_file" on cgroup v2, "total_inactive_file" on v1.
func workingSet(m container.MemoryStats) int64 {
	inactive, ok := m.Stats["inactive_file"]
	if !ok {
		inactive = m.Stats["total_inactive_file"]
	}
	if inactive >= m.Usage {
		return 0
	}
	return int64(m.Usage - inactive)
}
