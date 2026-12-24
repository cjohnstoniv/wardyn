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
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var _ runner.OutputRecoverer = (*Driver)(nil)

// errRecordingOnlyOutput is RecoverOutput's answer for a recording-only run: its container log holds none of its
// output, which its recording alone keeps. The control plane reads such a run's output from the recording and never
// asks; an empty read here would pass for a run that printed nothing.
var errRecordingOnlyOutput = errors.New("k8s: this run's output is kept in its recording alone; read it from there")

// RecoverOutput implements runner.OutputRecoverer: it reads the agent exec
// container's log from its first byte into w. The kubelet keeps that log for as
// long as the pod lives, which is what makes the output recoverable here. A
// container that has terminated is read to its end (no follow); one still
// running is followed until it exits, which is how a process that adopts a live
// run resumes the capture, and a follow that ends early is resumed
// (execLogStream). A pod that is gone is runner.ErrSandboxGone; a pod
// that never got the exec container has no output, which is an empty read.
// ctx bounds the whole read, the wait for a container that has not started yet
// included. A recorded exec's log is read through copyExecLog. A recording-only run's
// pod is errRecordingOnlyOutput.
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
		if recordingOnlyPod(pod) {
			return errRecordingOnlyOutput
		}
		if !hasExecContainer(pod) || execContainerNeverStarts(pod) {
			return nil
		}
		if execContainerStarted(pod) {
			follow := !execContainerTerminated(pod)
			rc, err := pods.GetLogs(ref, &corev1.PodLogOptions{Container: execContainerName, Follow: follow}).Stream(ctx)
			if err != nil {
				return err
			}
			runEnd, drop := d.execEnd(ref)
			defer drop()
			log := newExecLogStream(ctx, pods, ref, bell, rc, follow, runEnd)
			defer log.close()
			return copyExecLog(w, log, execRecorded(pod))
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

// execRecorded is whether pod's agent exec runs under the recorder: its command is recordCmd's, under the
// kernel.enforce gate too, which passes the recorder's stdout on. Read from the pod, so a process that adopts the run decides as the one that started it did, whatever its own Config.Record.
func execRecorded(pod *corev1.Pod) bool {
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == execContainerName {
			cmd := gatedCmd(ec.Command)
			return len(cmd) > 0 && cmd[0] == "wardyn-rec"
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
// with it and ends without the second is answered errRecorderCutShort, with what it held copied. A log whose first line is
// sealed (types.RecorderSealEnv) ends only at the closing line with the same seal, which the agent cannot print, and
// whatever follows that line is not output. A read error is
// returned after the bytes held back at that point are copied, unless they are the closing line and its diagnostics; a
// write error is returned as it is, with nothing more written. The diagnostics held back are at most maxHeldDiagnostics:
// a log that goes on past them did not end at the closing line.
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
	seal, opened := strings.CutPrefix(string(first), types.RecorderStdoutLine) // "\n", or a space, the seal and "\n"
	sealed := strings.HasPrefix(seal, " ")
	if err != nil || !opened || (seal != "\n" && !sealed) {
		return errRecorderNoStdout
	}
	end := &endHolder{w: w, end: []byte(types.RecorderStdoutEndLine + seal), prefix: []byte(recorderLogPrefix), sealed: sealed}
	if s, ok := log.(*execLogStream); ok {
		s.closed = end.closed // a read that ends after the closing line ends the log, with no read again
	}
	if _, err := io.Copy(end, br); err != nil {
		if end.failed {
			return err
		}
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

// maxHeldDiagnostics bounds all the diagnostics held back after the closing line. A log that goes on past it was not
// ending there, so what was held is output and the copy keeps following the log for a later closing line.
const maxHeldDiagnostics = 16 << 10

// endHolder passes what is written to w except a trailing types.RecorderStdoutEndLine and the recorder's diagnostic lines
// after it: it holds back only the tail of the stream that could still turn out to be that, so output is delayed by at
// most the few bytes that start it and the diagnostics after it, never more than maxHeldDiagnostics of those. It checks
// each held byte once, as it arrives.
type endHolder struct {
	w      io.Writer
	end    []byte
	prefix []byte
	// held starts at a possible closing line and is every byte of it so far; each of them has been checked.
	held []byte
	// lineStart is where the diagnostic line held last starts in held: 0 until the closing line is held whole.
	lineStart int
	// failed is whether a write to w failed.
	failed  bool
	overCap bool // the last byte held passed maxHeldDiagnostics
	// sealed is whether end carries the log's seal: the copy then ends at it, and nothing after it is held or written.
	sealed bool
}

// ended reports whether the sealed closing line has been read.
func (h *endHolder) ended() bool { return h.sealed && h.lineStart > 0 }

// Write holds back what could be the closing line and its diagnostics and passes the rest.
func (h *endHolder) Write(p []byte) (int, error) {
	if err := h.push(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (h *endHolder) push(p []byte) error {
	for len(p) > 0 && !h.ended() {
		if len(h.held) == 0 {
			i := h.beginning(p)
			if err := h.out(p[:i]); err != nil {
				return err
			}
			p = p[i:]
		}
		fits := true
		for len(p) > 0 && fits && !h.ended() {
			h.held = append(h.held, p[0])
			p = p[1:]
			fits = h.fits()
		}
		if !fits {
			if err := h.reject(); err != nil {
				return err
			}
		}
	}
	return nil
}

// beginning is where in p a closing line could begin, or len(p) if none could.
func (h *endHolder) beginning(p []byte) int {
	for i := 0; i < len(p); i++ {
		j := bytes.IndexByte(p[i:], h.end[0])
		if j < 0 {
			break
		}
		i += j
		n := min(len(h.end), len(p)-i)
		if bytes.Equal(p[i:i+n], h.end[:n]) {
			return i
		}
	}
	return len(p)
}

// fits reports whether the held bytes, whose last has just been added, are still the beginning of the closing line and
// its diagnostics: the closing line, then only complete or still-open lines that start with the recorder's prefix, in
// all at most maxHeldDiagnostics.
func (h *endHolder) fits() bool {
	k := len(h.held) - 1
	c := h.held[k]
	if h.lineStart == 0 {
		if c != h.end[k] {
			return false
		}
		if k+1 == len(h.end) {
			h.lineStart = len(h.end)
		}
		return true
	}
	if at := k - h.lineStart; at < len(h.prefix) && c != h.prefix[at] {
		return false
	}
	if k+1-h.lineStart > maxDiagnosticLine {
		return false
	}
	if c == '\n' {
		h.lineStart = k + 1
	}
	if k+1-len(h.end) > maxHeldDiagnostics {
		h.overCap = true
		return false
	}
	return true
}

// reject writes what is held that cannot be the closing line and its diagnostics, and takes the rest of it as new input:
// the line that did not fit, whose bytes could begin a closing line, or after a partial closing line its bytes after the
// first. Another possible closing line that began in what is written would have ended at the line that did not fit too,
// except past the cap, which counts from the first closing line held: then the copy goes on holding from the next closing
// line already held, if there is one, whose diagnostics so far all fit.
func (h *endHolder) reject() error {
	from := h.lineStart
	if from == 0 {
		from = 1
	}
	if h.overCap {
		h.overCap = false
		if i := bytes.Index(h.held[1:from], h.end); i >= 0 {
			keep := 1 + i
			if err := h.out(h.held[:keep]); err != nil {
				return err
			}
			h.held, h.lineStart = h.held[keep:], h.lineStart-keep
			return nil
		}
	}
	rest := append([]byte(nil), h.held[from:]...)
	held := h.held[:from]
	h.held, h.lineStart = h.held[:0], 0
	if err := h.out(held); err != nil {
		return err
	}
	return h.push(rest)
}

func (h *endHolder) out(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if _, err := h.w.Write(b); err != nil {
		h.failed = true
		return err
	}
	return nil
}

// release drops what it held back if that is the closing line and its diagnostics, and reports that the copy ended with
// them; otherwise what it held is output, and it is written.
func (h *endHolder) release() (closed bool, err error) {
	if h.closed() {
		h.held, h.lineStart = nil, 0
		return true, nil
	}
	held := h.held
	h.held, h.lineStart = nil, 0
	return false, h.out(held)
}

// closed reports whether what is held is the whole closing line and, after it, only the recorder's diagnostics.
func (h *endHolder) closed() bool { return len(h.held) >= len(h.end) }
