// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"fmt"
	"maps"
	"strconv"

	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// labelRecord stamps the agent container with its run's recording choice at create
// (SandboxSpec.RecordWithin), so every later exec, attach and revive follows the run's own choice
// and never the driver-wide Config.Record alone: one driver runs recorded and unrecorded runs side
// by side, and a runnerd restart keeps each run's choice.
const labelRecord = "wardyn.record"

// recordsLabels is whether the run whose agent carries labels is recorded: its own choice within
// Config.Record. An agent created before the label existed follows Config.Record, as it did then.
func (d *Driver) recordsLabels(labels map[string]string) bool {
	v, ok := labels[labelRecord]
	if !ok {
		return d.cfg.Record
	}
	rec, _ := strconv.ParseBool(v)
	return d.cfg.Record && rec
}

// recordsAgent is recordsLabels for the agent container ref, under Exec's rule: an inspect that
// fails again on one retry is ErrRecordingChoiceUnknown, never a guess either way.
func (d *Driver) recordsAgent(ctx context.Context, ref string) (bool, error) {
	if !d.cfg.Record {
		return false, nil
	}
	insp, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		insp, err = d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	}
	if err != nil {
		return false, fmt.Errorf("docker: %w: %v", runner.ErrRecordingChoiceUnknown, err)
	}
	if insp.Container.Config == nil {
		return d.cfg.Record, nil
	}
	return d.recordsLabels(insp.Container.Config.Labels), nil
}

// labelRecFrame stamps a krun agent's container with whether the driver asked its recorder to frame the terminal copy
// (types.RecorderTerminalEnv), "true" or "false". It is set on every such container, so neither an image's own label
// nor its ENV decides how RecoverOutput reads the log back; a container without it, which an older runner created, is
// read as it is.
const labelRecFrame = "wardyn.rec-frame"

// withFrameLabel is labels, copied, with labelRecFrame set to framed.
func withFrameLabel(labels map[string]string, framed bool) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	out[labelRecFrame] = strconv.FormatBool(framed)
	return out
}

// withRecordLabel stamps labelRecord on an agent's labels, after any caller-supplied entry.
func withRecordLabel(labels map[string]string, record bool) map[string]string {
	labels[labelRecord] = strconv.FormatBool(record)
	return labels
}
