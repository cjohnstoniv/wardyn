// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"bufio"
	"context"
	"errors"
	"io"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var _ runner.OutputRecoverer = (*Driver)(nil)

// RecoverOutput implements runner.OutputRecoverer: it reads the agent exec
// container's log from its first byte into w. The kubelet keeps that log for as
// long as the pod lives, which is what makes the output recoverable here. A
// container that has terminated is read to its end (no follow); one still
// running is followed until it exits, which is how a process that adopts a live
// run resumes the capture. A pod that is gone is runner.ErrSandboxGone; a pod
// that never got the exec container has no output, which is an empty read.
// ctx bounds the whole read, the wait for a container that has not started yet
// included. A recorded exec's log is read through copyExecLog.
func (d *Driver) RecoverOutput(ctx context.Context, ref string, w io.Writer) error {
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return err
	}
	pods := d.clientset.CoreV1().Pods(ns)
	bell := d.podBell(ns, ref)
	defer bell.stop()
	for {
		pod, err := pods.Get(ctx, ref, metav1.GetOptions{})
		switch {
		case isNotFound(err):
			return runner.ErrSandboxGone
		case err != nil:
			return err
		}
		if !hasExecContainer(pod) || execContainerNeverStarts(pod) {
			return nil
		}
		if execContainerStarted(pod) {
			bell.stop() // the log stream lasts the run and needs no bell
			rc, err := pods.GetLogs(ref, &corev1.PodLogOptions{Container: execContainerName, Follow: !execContainerTerminated(pod)}).Stream(ctx)
			if err != nil {
				return err
			}
			defer rc.Close()
			return copyExecLog(w, rc, execRecorded(pod))
		}
		// Read again on the pod's next change, or every execWaitPollInterval while the pod watch is not live.
		if err := bell.sleep(ctx, execWaitPollInterval, podWatchLongResync); err != nil {
			return err
		}
	}
}

// hasExecContainer reports whether the agent exec container was ever added to pod.
func hasExecContainer(pod *corev1.Pod) bool {
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == execContainerName {
			return true
		}
	}
	return false
}

// execContainerTerminated reports whether the agent exec container has exited.
func execContainerTerminated(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name == execContainerName {
			return cs.State.Terminated != nil
		}
	}
	return false
}

// errRecorderNoStdout is a recorded exec whose log did not open with types.RecorderStdoutLine: the image's wardyn-rec
// predates copying the recorded terminal output to stdout, and asciinema writes none to a stdout that is not a
// terminal. The capture's drain ends in it, so the capture is incomplete rather than a complete, empty one; the run's
// recording still holds the terminal.
var errRecorderNoStdout = errors.New("k8s: the agent image's wardyn-rec does not copy the recorded output to the container log")

// execRecorded is whether pod's agent exec runs under the recorder: its command is recordCmd's. Read from the pod, so
// a process that adopts the run decides as the one that started it did, whatever its own Config.Record.
func execRecorded(pod *corev1.Pod) bool {
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == execContainerName {
			return len(ec.Command) > 0 && ec.Command[0] == "wardyn-rec"
		}
	}
	return false
}

// copyExecLog copies the agent exec container's log into w. A recorded exec's log opens with wardyn-rec's
// types.RecorderStdoutLine, which is not output and is dropped; a recorded log that does not is copied whole and
// answered errRecorderNoStdout.
func copyExecLog(w io.Writer, log io.Reader, recorded bool) error {
	if !recorded {
		_, err := io.Copy(w, log)
		return err
	}
	br := bufio.NewReader(log)
	first, err := br.ReadSlice('\n')
	if err == nil && string(first) == types.RecorderStdoutLine+"\n" {
		_, err = io.Copy(w, br)
		return err
	}
	if len(first) > 0 {
		if _, werr := w.Write(first); werr != nil {
			return werr
		}
	}
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
		return err
	}
	if _, err := io.Copy(w, br); err != nil {
		return err
	}
	return errRecorderNoStdout
}
