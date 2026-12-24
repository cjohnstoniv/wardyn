// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A start removes what an earlier process of this runner left of its probes and image conversions, and nothing
// else: not another runner's or deployment's probe, not a probe that names no runner, not a finished image and
// not a run's directory.
func TestSweepVMStartLeftovers(t *testing.T) {
	f := newFakeDocker()
	d := newWithClient(f, Config{RunnerID: uuid.NewString(), InternalNetwork: "wardyn-internal"})
	with := func(k, v string) map[string]string {
		l := maps.Clone(d.probeLabels())
		l[k] = v
		return l
	}
	unnamed := d.probeLabels()
	delete(unnamed, runner.LabelRunnerID)
	labels := map[string]map[string]string{"ours": d.probeLabels(), "unnamed": unnamed, "other-runner": with(runner.LabelRunnerID, uuid.NewString()),
		"other-deployment": with(labelDeployment, "elsewhere"), "a-relay": with(labelComponent, componentVMNet)}
	for name, l := range labels {
		if _, err := f.ContainerCreate(context.Background(), client.ContainerCreateOptions{Name: name, Config: &container.Config{Image: "q", Labels: l}}); err != nil {
			t.Fatal(err)
		}
		f.listItems = append(f.listItems, container.Summary{ID: name, Labels: l})
	}
	state, id := t.TempDir(), strings.Repeat("0a1b", 16)
	dirs := map[string]bool{ // whether the start keeps it
		"probe-123":                          false,
		"images/v2/" + id + ".tmp-99":        false,
		"images/win1/" + id + ".tmp-98":      false,
		"images/v2/" + id:                    true,
		"saved-probe-1":                      true,
		"probe-1-output":                     true,
		"images/v2/saved.tmp-1":              true,
		"images/v2/" + id + ".tmp-copy":      true,
		"runs/" + uuid.NewString():           true,
		"runs/" + uuid.NewString() + "/disk": true,
	}
	for dir := range dirs {
		if err := os.MkdirAll(filepath.Join(state, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, dir, "rootfs.tar"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SweepVMStartLeftovers(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for name := range labels {
		if removed := f.containers[name].removed; removed != (name == "ours") {
			t.Errorf("container %s removed = %v", name, removed)
		}
	}
	for dir, keep := range dirs {
		if _, err := os.Stat(filepath.Join(state, dir)); (err == nil) != keep {
			t.Errorf("%s: %v, want kept = %v", dir, err, keep)
		}
	}
	if err := d.SweepVMStartLeftovers(context.Background(), filepath.Join(state, "absent")); err != nil {
		t.Errorf("a runner with no VM state: %v", err)
	}
}
