// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// componentVMProbe is a start-up probe's container (ProbeVM, ProbeWindowsVM). No run owns one.
const componentVMProbe = "vmprobe"

// The marks os.MkdirTemp names carry: a probe's directory in the state directory, and an image conversion's in
// its image cache.
const (
	vmProbeDirPrefix = "probe-"
	vmImageTmpMark   = ".tmp-"
)

// probeLabels are a start-up probe container's, which name its runner and deployment.
func (d *Driver) probeLabels() map[string]string {
	l := map[string]string{labelManaged: "true", labelComponent: componentVMProbe, labelDeployment: d.cfg.InternalNetwork}
	maps.Copy(l, d.runnerIDLabel())
	return l
}

// SweepVMStartLeftovers removes what a crash of an earlier runner process left of its start-up probes and of its
// image conversions: the probes' containers and directories, and the conversions' directories, each up to a whole
// image export. No run owns them, so the orphan sweep never finds them. wardyn-runnerd calls it once, holding the
// state directory's lock and before it probes or converts anything itself, so all of them are a dead process's.
// A probe container an earlier release made does not name its runner and is left alone.
func (d *Driver) SweepVMStartLeftovers(ctx context.Context, stateDir string) error {
	var errs []error
	if lister, ok := d.cli.(containerListerAPI); ok && d.cfg.RunnerID != "" {
		res, err := lister.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelComponent+"="+componentVMProbe)})
		if err != nil {
			errs = append(errs, fmt.Errorf("docker: list leftover VM probes: %w", err))
		}
		for _, c := range res.Items {
			if c.Labels[labelComponent] != componentVMProbe || c.Labels[runner.LabelRunnerID] != d.cfg.RunnerID || d.otherDeployment(c.Labels) {
				continue
			}
			if _, err := d.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !isNotFound(err) {
				errs = append(errs, fmt.Errorf("docker: remove leftover VM probe %s: %w", c.ID, err))
			}
		}
	}
	images := filepath.Join(stateDir, "images")
	for _, p := range [][2]string{{stateDir, vmProbeDirPrefix}, {filepath.Join(images, vmImageCacheFormat), vmImageTmpMark}, {filepath.Join(images, winVMImageCacheFormat), vmImageTmpMark}} {
		des, err := os.ReadDir(p[0])
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("docker: read the VM state directory: %w", err))
		}
		for _, de := range des {
			if !de.IsDir() || !strings.Contains(de.Name(), p[1]) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(p[0], de.Name())); err != nil {
				errs = append(errs, fmt.Errorf("docker: remove a leftover VM directory: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}
