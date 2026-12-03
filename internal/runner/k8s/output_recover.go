// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"bufio"
	"bytes"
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

// errRecorderNoStdout is a recorded exec whose log did not open with types.RecorderStdoutLine. Either the agent image's
// wardyn-rec predates copying the recorded terminal output to stdout (asciinema writes none to a stdout that is not a
// terminal), or an older server started the exec without asking for the copy (a recovery pending across the upgrade),
// or the log lost its first line to rotation. The capture's drain ends in it, so the capture is incomplete rather than a
// complete, empty one; the run's recording still holds the terminal.
var errRecorderNoStdout = errors.New("k8s: the recorded exec's log did not open with wardyn-rec's output line: the agent image's " +
	"wardyn-rec does not copy the recorded output to the container log, or an older server started it (a recovery pending across the upgrade), or the log was rotated")

// errRecorderCutShort is a recorded exec whose log opened with types.RecorderStdoutLine but did not end with
// types.RecorderStdoutEndLine: the recorder's copy stopped before the end of the cast (it did not decode, or the recorder
// or its output was cut off). What the log held is in the capture, which is incomplete.
var errRecorderCutShort = errors.New("k8s: the recorded exec's log did not end with wardyn-rec's closing line: the recorder's copy of the output stopped early")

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

// noStdoutWarning is the log line for a recorded exec this server started whose log did not open with the recorder's
// line: the agent image's wardyn-rec may not copy the output, or the log lost its first line to rotation.
const noStdoutWarning = "wardynd: exec output tail: the recorded exec's log did not open with wardyn-rec's output line: the agent image's wardyn-rec may not copy the recorded output to the container log, or the log was rotated; this run keeps none, so use an agent image from this release"

// copyExecLog copies the agent exec container's log into w. A recorded exec's log opens with wardyn-rec's
// types.RecorderStdoutLine and ends with types.RecorderStdoutEndLine, neither of which is output and both of which are
// dropped; the recorder may follow the closing line with diagnostics of its own, lines that start with recorderLogPrefix,
// which are dropped too and leave the copy complete. A recorded log that does not open with the first is not copied at
// all and is answered errRecorderNoStdout: without the recorder's word that the bytes are the terminal's, they may be its
// diagnostics, so the capture is empty and incomplete, as docs/operations/streaming-output.md says. A log that opened
// with it and ends without the second is answered errRecorderCutShort, with what it held copied. A read error is
// returned after the bytes held back at that point are copied, unless they are the closing line and its diagnostics.
func copyExecLog(w io.Writer, log io.Reader, recorded bool) error {
	if !recorded {
		_, err := io.Copy(w, log)
		return err
	}
	br := bufio.NewReader(log)
	first, err := br.ReadSlice('\n')
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
		return err
	}
	if err != nil || string(first) != types.RecorderStdoutLine+"\n" {
		return errRecorderNoStdout
	}
	end := &endHolder{w: w, end: []byte(types.RecorderStdoutEndLine + "\n"), prefix: []byte(recorderLogPrefix)}
	if _, err := io.Copy(end, br); err != nil {
		if _, ferr := end.release(); ferr != nil {
			return ferr
		}
		return err
	}
	closed, err := end.release()
	if err != nil {
		return err
	}
	if !closed {
		return errRecorderCutShort
	}
	return nil
}

// recorderLogPrefix starts every line wardyn-rec writes to its own stderr, and so to the log: the recorded output's first
// and closing lines and its diagnostics.
const recorderLogPrefix = "wardyn-rec: "

// maxDiagnosticLine bounds one recorder diagnostic held back after the closing line; a longer line is output.
const maxDiagnosticLine = 4 << 10

// endHolder passes what is written to w except a trailing types.RecorderStdoutEndLine and the recorder's diagnostic lines
// after it: it holds back only the tail of the stream that could still turn out to be that, so output is delayed by at
// most the few bytes that start it (and a diagnostic line, which the recorder writes after the end of the output).
type endHolder struct {
	w      io.Writer
	end    []byte
	prefix []byte
	held   []byte
}

// closingTail reports whether b is a possible beginning of the closing line and its diagnostics, and whether it is the
// whole of them: the closing line, then only complete or still-open lines that start with the recorder's prefix.
func (h *endHolder) closingTail(b []byte) (possible, closed bool) {
	if len(b) <= len(h.end) {
		return bytes.HasPrefix(h.end, b), bytes.Equal(b, h.end)
	}
	if !bytes.HasPrefix(b, h.end) {
		return false, false
	}
	for rest := b[len(h.end):]; len(rest) > 0; {
		line, more := rest, []byte(nil)
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line, more = rest[:nl+1], rest[nl+1:]
		}
		if len(line) > maxDiagnosticLine || !bytes.HasPrefix(line, h.prefix) && !(more == nil && bytes.HasPrefix(h.prefix, line)) {
			return false, false
		}
		rest = more
	}
	return true, true
}

func (h *endHolder) Write(p []byte) (int, error) {
	buf := append(h.held, p...)
	keep := len(buf)
	for i := 0; i < len(buf); {
		j := bytes.IndexByte(buf[i:], h.end[0])
		if j < 0 {
			break
		}
		i += j
		if possible, _ := h.closingTail(buf[i:]); possible {
			keep = i
			break
		}
		i++
	}
	if keep > 0 {
		if _, err := h.w.Write(buf[:keep]); err != nil {
			return 0, err
		}
	}
	h.held = append([]byte(nil), buf[keep:]...)
	return len(p), nil
}

// release drops what it held back if that is the closing line and its diagnostics, and reports that the copy ended with
// them; otherwise what it held is output, and it is written.
func (h *endHolder) release() (closed bool, err error) {
	held := h.held
	h.held = nil
	if _, closed := h.closingTail(held); closed && len(held) >= len(h.end) {
		return true, nil
	}
	if len(held) > 0 {
		if _, err := h.w.Write(held); err != nil {
			return false, err
		}
	}
	return false, nil
}
