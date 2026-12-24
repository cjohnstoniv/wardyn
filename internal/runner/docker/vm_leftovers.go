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
	"regexp"

	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// componentVMProbe is a start-up probe's container (ProbeVM, ProbeWindowsVM). No run owns one.
const componentVMProbe = "vmprobe"

// What os.MkdirTemp puts its own digits after: a probe's directory in the state directory, and an image
// conversion's, after the image id, in its image cache.
const (
	vmProbeDirPrefix = "probe-"
	vmImageTmpMark   = ".tmp-"
)

// The whole names those make. A directory with any other name is not known to be a leftover.
var (
	vmProbeDirName = regexp.MustCompile(`^` + regexp.QuoteMeta(vmProbeDirPrefix) + `[0-9]+$`)
	vmImageTmpName = regexp.MustCompile(`^[0-9a-f]{64}` + regexp.QuoteMeta(vmImageTmpMark) + `[0-9]+$`)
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
	for dir, name := range map[string]*regexp.Regexp{stateDir: vmProbeDirName, filepath.Join(images, vmImageCacheFormat): vmImageTmpName, filepath.Join(images, winVMImageCacheFormat): vmImageTmpName} {
		des, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("docker: read the VM state directory: %w", err))
		}
		for _, de := range des {
			if !de.IsDir() || !name.MatchString(de.Name()) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(dir, de.Name())); err != nil {
				errs = append(errs, fmt.Errorf("docker: remove a leftover VM directory: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}
