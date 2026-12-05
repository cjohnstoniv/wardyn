// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"errors"
	"strconv"

	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// labelRecord stamps the agent pod with its run's recording choice at create, so every later exec
// follows the run's own choice and never this driver's Config.Record alone.
const labelRecord = "wardyn.record"

// recordsPod is whether an exec in pod is recorded: the pod's own choice within Config.Record. A pod
// created before the label existed follows Config.Record, as it did then.
func (d *Driver) recordsPod(pod *corev1.Pod) bool {
	v, ok := pod.Labels[labelRecord]
	if !ok {
		return d.cfg.Record
	}
	rec, _ := strconv.ParseBool(v)
	return d.cfg.Record && rec
}

// labelRecordOutput stamps the agent pod of a run whose terminal output is kept in its recording alone
// (SandboxSpec.RecordingOnly), so every exec on it, a restarted runner's included, keeps the output out of the
// container log (recordingOnlyPod).
const labelRecordOutput = "wardyn.record-output"

// errRecordingOnlyUnrecorded refuses a recording-only run that would not be recorded: its output would be kept
// nowhere. The control plane never sends one; a runner whose recording was turned off since refuses it here.
var errRecordingOnlyUnrecorded = errors.New("k8s: a recording-only run must be recorded, and this runner would not record it")

// recordingOnlyRefusal is errRecordingOnlyUnrecorded for spec under the substrate setting ceiling, nil otherwise.
func recordingOnlyRefusal(spec runner.SandboxSpec, ceiling bool) error {
	if spec.RecordingOnly && !spec.RecordWithin(ceiling) {
		return errRecordingOnlyUnrecorded
	}
	return nil
}

// stampRecording writes the agent pod's recording labels from spec at its create or import (labelRecord,
// labelRecordOutput), after placement, which replaces the pod's labels.
func stampRecording(pod *corev1.Pod, spec runner.SandboxSpec, ceiling bool) error {
	if err := recordingOnlyRefusal(spec, ceiling); err != nil {
		return err
	}
	pod.Labels[labelRecord] = strconv.FormatBool(spec.RecordWithin(ceiling))
	if spec.RecordingOnly {
		pod.Labels[labelRecordOutput] = string(types.RecordingOutputOnly)
	}
	return nil
}

// recordingOnlyPod is whether pod's run keeps its terminal output in its recording alone.
func recordingOnlyPod(pod *corev1.Pod) bool {
	return pod.Labels[labelRecordOutput] == string(types.RecordingOutputOnly)
}
