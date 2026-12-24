// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RecoverOutput reads the exec container's log from its first byte: a finished
// container to its end without following, a running one followed, and once it
// has exited its log read to its end again past what the follow took; a pod
// that is gone is ErrSandboxGone, and a pod that never got the exec container
// has no output to read and no log read is made.
func TestRecoverOutput(t *testing.T) {
	withExecCmd := func(st corev1.ContainerState, command ...string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName, Command: command}}}
			p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: execContainerName, State: st}}
		}
	}
	withExec := func(st corev1.ContainerState) func(*corev1.Pod) { return withExecCmd(st) }
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	terminated := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
	neverStarts := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
	for _, tc := range []struct {
		name       string
		shape      func(*corev1.Pod)
		deletePod  bool
		logBody    string // the exec container's log; "all of it\n" when empty
		wantOut    string
		wantErr    error
		wantFollow *bool
		exits      bool // the container exits as its log is first read
	}{
		{name: "a finished container is read to its end, not followed", shape: withExec(terminated), wantOut: "all of it\n", wantFollow: new(false)},
		{name: "a running container is followed", shape: withExec(running), wantOut: "all of it\n", wantFollow: new(true), exits: true},
		{name: "a container that never starts has no log", shape: withExec(neverStarts)},
		{name: "a pod with no exec container has no output", shape: func(*corev1.Pod) {}},
		{name: "a pod that is gone", deletePod: true, wantErr: runner.ErrSandboxGone},
		{name: "a recorded exec's log drops the recorder's line", shape: withExecCmd(terminated, "wardyn-rec", "--", "agent-run"), logBody: types.RecorderStdoutLine + "\nall of it\n" + types.RecorderStdoutEndLine + "\n", wantOut: "all of it\n", wantFollow: new(false)},
		{name: "a recorded exec without the recorder's line is incomplete", shape: withExecCmd(terminated, "wardyn-rec", "--", "agent-run"), wantErr: errRecorderNoStdout, wantFollow: new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
			if tc.shape != nil {
				pod, err := cs.CoreV1().Pods(testNamespace).Get(t.Context(), ref, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				tc.shape(pod)
				if _, err := cs.CoreV1().Pods(testNamespace).Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.deletePod {
				if err := cs.CoreV1().Pods(testNamespace).Delete(t.Context(), ref, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			var opts []*corev1.PodLogOptions
			cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "log" {
					return false, nil, nil
				}
				opts = append(opts, a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions))
				if tc.exits && len(opts) == 1 {
					if obj, err := cs.Tracker().Get(podsGVR, testNamespace, ref); err == nil {
						pod := obj.(*corev1.Pod).DeepCopy()
						pod.Status.EphemeralContainerStatuses[0].State = terminated
						_ = cs.Tracker().Update(podsGVR, pod, testNamespace)
					}
				}
				body := tc.logBody
				if body == "" {
					body = "all of it\n"
				}
				return true, &runtime.Unknown{Raw: []byte(body)}, nil
			})
			out := &lockedBuffer{}
			err := d.RecoverOutput(t.Context(), ref, out)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("RecoverOutput = %v, want %v", err, tc.wantErr)
			}
			if out.String() != tc.wantOut {
				t.Errorf("recovered %q, want %q", out.String(), tc.wantOut)
			}
			if tc.wantFollow == nil {
				if len(opts) != 0 {
					t.Fatalf("%d log reads, want none", len(opts))
				}
				return
			}
			reads := 1
			if tc.exits {
				reads = 2
			}
			if len(opts) != reads || opts[0].Container != execContainerName || opts[0].Follow != *tc.wantFollow || opts[0].SinceTime != nil || opts[0].TailLines != nil {
				t.Fatalf("log reads %+v, want %d of the exec container from its start, the first with Follow=%v", opts, reads, *tc.wantFollow)
			}
			if tc.exits && (opts[1].Follow || opts[1].SinceTime != nil || opts[1].TailLines != nil) {
				t.Fatalf("log reads %+v, want the exited container's log read again from its start, not followed", opts)
			}
		})
	}
}

// A container that has not started yet is waited for, bounded by ctx.
func TestRecoverOutput_WaitIsBoundedByTheContext(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	pod, _ := cs.CoreV1().Pods(testNamespace).Get(t.Context(), ref, metav1.GetOptions{})
	pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName}}}
	if _, err := cs.CoreV1().Pods(testNamespace).Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := d.RecoverOutput(ctx, ref, &lockedBuffer{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RecoverOutput = %v, want the context's deadline", err)
	}
}

// TestCopyExecLog: a recorded exec's log opens with the recorder's line and ends with its closing line, both dropped; one
// that does not open with it is not copied and is answered errRecorderNoStdout; one that opened with it and has no closing
// line is copied and answered errRecorderCutShort; an unrecorded exec's log is copied as it is.
func TestCopyExecLog(t *testing.T) {
	marker := types.RecorderStdoutLine + "\n"
	endLine := types.RecorderStdoutEndLine + "\n"
	readErr := errors.New("connection reset")
	diag := "wardyn-rec: recording delivery failed (non-fatal): x\n"
	for _, tc := range []struct {
		name     string
		log      io.Reader
		recorded bool
		wantOut  string
		wantErr  error
	}{
		{"unrecorded is copied as it is", strings.NewReader("a\nb\n"), false, "a\nb\n", nil},
		{"recorded drops the recorder's lines", strings.NewReader(marker + "a\r\n" + endLine), true, "a\r\n", nil},
		{"recorded with no output is complete", strings.NewReader(marker + endLine), true, "", nil},
		{"the closing line follows an unfinished line", strings.NewReader(marker + "a" + endLine), true, "a", nil},
		{"a closing line inside the output is output", strings.NewReader(marker + endLine + "a\n" + endLine), true, endLine + "a\n", nil},
		{"recorder diagnostics after the closing line are dropped", strings.NewReader(marker + "out\n" + endLine + diag), true, "out\n", nil},
		{"several diagnostics after the closing line are dropped", strings.NewReader(marker + "out\n" + endLine + diag + diag), true, "out\n", nil},
		{"a diagnostic cut off after the closing line is dropped", strings.NewReader(marker + "out\n" + endLine + diag[:20]), true, "out\n", nil},
		{"a line after the closing line that is not the recorder's keeps the closing line as output and is cut short", strings.NewReader(marker + "out\n" + endLine + "late\n"), true, "out\n" + endLine + "late\n", errRecorderCutShort},
		{"a plain line after the diagnostics keeps them as output and is cut short", strings.NewReader(marker + "out\n" + endLine + diag + "late\n"), true, "out\n" + endLine + diag + "late\n", errRecorderCutShort},
		{"diagnostics with no closing line are cut short", strings.NewReader(marker + "out\n" + diag), true, "out\n" + diag, errRecorderCutShort},
		{"a partial closing line is output and cut short", strings.NewReader(marker + "a\nwardyn-rec: terminal"), true, "a\nwardyn-rec: terminal", errRecorderCutShort},
		{"opened but never closed is cut short", strings.NewReader(marker + "a\n"), true, "a\n", errRecorderCutShort},
		{"opened and nothing else is cut short", strings.NewReader(marker), true, "", errRecorderCutShort},
		{"recorded without the line copies nothing", strings.NewReader("a\n"), true, "", errRecorderNoStdout},
		{"recorded and empty is incomplete", strings.NewReader(""), true, "", errRecorderNoStdout},
		{"recorded line without its newline copies nothing", strings.NewReader(types.RecorderStdoutLine), true, "", errRecorderNoStdout},
		{"recorded long first line copies nothing", strings.NewReader(strings.Repeat("x", 5000) + "\n"), true, "", errRecorderNoStdout},
		{"recorded line then a read error is that error", io.MultiReader(strings.NewReader(marker+"a\n"), &failingReader{readErr}), true, "a\n", readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := copyExecLog(&out, tc.log, tc.recorded)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("copyExecLog = %v, want %v", err, tc.wantErr)
			}
			if out.String() != tc.wantOut {
				t.Errorf("copied %q, want %q", out.String(), tc.wantOut)
			}
		})
	}
}

// A sealed log ends at the closing line that carries its seal and nowhere else: one the task printed is output, and
// nothing the recorder writes after the sealed one, whatever its shape or size, makes the copy incomplete.
func TestCopyExecLog_Sealed(t *testing.T) {
	const seal = " K7QDW2NSEALWORD"
	marker, endLine := types.RecorderStdoutLine+seal+"\n", types.RecorderStdoutEndLine+seal+"\n"
	plain, other := types.RecorderStdoutEndLine+"\n", types.RecorderStdoutEndLine+" GUESSED\n"
	for _, tc := range []struct {
		name, log, wantOut string
		wantErr            error
	}{
		{"the sealed line ends it", marker + "out\n" + endLine, "out\n", nil},
		{"a plain closing line is output and cut short", marker + "out\n" + plain, "out\n" + plain, errRecorderCutShort},
		{"another seal is output and cut short", marker + "out\n" + other, "out\n" + other, errRecorderCutShort},
		{"a printed closing line, then the sealed one", marker + plain + other + endLine, plain + other, nil},
		{"a diagnostic of several lines after it", marker + "out\n" + endLine + "wardyn-rec: failed:\nsecond line\n", "out\n", nil},
		{"a long diagnostic after it", marker + "out\n" + endLine + strings.Repeat("x", 2*maxHeldDiagnostics) + "\n", "out\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rd := range []io.Reader{strings.NewReader(tc.log), iotest.OneByteReader(strings.NewReader(tc.log))} {
				var out strings.Builder
				if err := copyExecLog(&out, rd, true); !errors.Is(err, tc.wantErr) || out.String() != tc.wantOut {
					t.Errorf("copyExecLog = %q, %v; want %q, %v", out.String(), err, tc.wantOut, tc.wantErr)
				}
			}
		})
	}
}

// The closing line is held back across writes of any size, so a log split mid-line copies what a whole one does.
func TestCopyExecLog_ClosingLineSplitAcrossReads(t *testing.T) {
	log := types.RecorderStdoutLine + "\nab\n" + types.RecorderStdoutEndLine + "\n"
	var out strings.Builder
	if err := copyExecLog(&out, iotest.OneByteReader(strings.NewReader(log)), true); err != nil || out.String() != "ab\n" {
		t.Fatalf("copyExecLog = %q, %v; want %q, nil", out.String(), err, "ab\n")
	}
}

// Diagnostics after the closing line are dropped whatever the reads split, and a plain line after them is output, with the
// log cut short.
func TestCopyExecLog_DiagnosticsSplitAcrossReads(t *testing.T) {
	diag := "wardyn-rec: recording delivery failed (non-fatal): x\n"
	whole := types.RecorderStdoutLine + "\nout\n" + types.RecorderStdoutEndLine + "\n" + diag
	for cut := len(types.RecorderStdoutLine) + 1; cut <= len(whole); cut++ {
		for _, rd := range []io.Reader{
			io.MultiReader(strings.NewReader(whole[:cut]), strings.NewReader(whole[cut:])),
			iotest.OneByteReader(strings.NewReader(whole)),
		} {
			var out strings.Builder
			if err := copyExecLog(&out, rd, true); err != nil || out.String() != "out\n" {
				t.Fatalf("cut %d: copyExecLog = %q, %v; want %q, nil", cut, out.String(), err, "out\n")
			}
		}
	}
	var out strings.Builder
	late := whole + "late\n"
	if err := copyExecLog(&out, iotest.OneByteReader(strings.NewReader(late)), true); !errors.Is(err, errRecorderCutShort) || out.String() != late[len(types.RecorderStdoutLine)+1:] {
		t.Fatalf("copyExecLog = %q, %v; want everything after the opening line, errRecorderCutShort", out.String(), err)
	}
}

// A read error copies the bytes held back for a closing line that never came, so the capture keeps them; the closing line
// and its diagnostics are not output even then.
func TestCopyExecLog_ReadErrorFlushesTheHeldTail(t *testing.T) {
	readErr := errors.New("connection reset")
	marker := types.RecorderStdoutLine + "\n"
	for _, tc := range []struct{ name, log, want string }{
		{"a partial closing line", marker + "ab\nwardyn-rec: terminal outp", "ab\nwardyn-rec: terminal outp"},
		{"one byte of one", marker + "ab\nw", "ab\nw"},
		{"the closing line", marker + "ab\n" + types.RecorderStdoutEndLine + "\n", "ab\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := copyExecLog(&out, io.MultiReader(strings.NewReader(tc.log), &failingReader{readErr}), true)
			if !errors.Is(err, readErr) || out.String() != tc.want {
				t.Fatalf("copyExecLog = %q, %v; want %q, %v", out.String(), err, tc.want, readErr)
			}
		})
	}
}

// What is held back after the closing line is bounded: a log that follows it with diagnostic lines without end is output,
// held at most maxHeldDiagnostics at a time, in time linear in its size; a later closing line still ends the copy.
func TestCopyExecLog_HeldDiagnosticsAreBounded(t *testing.T) {
	endLine := types.RecorderStdoutEndLine + "\n"
	diag := "wardyn-rec: recording delivery failed (non-fatal): x\n"
	h := &endHolder{w: io.Discard, end: []byte(endLine), prefix: []byte(recorderLogPrefix)}
	chunk := []byte(strings.Repeat(diag, 20))
	if _, err := h.Write([]byte(endLine)); err != nil {
		t.Fatal(err)
	}
	most, start := 0, time.Now()
	for written := 0; written < 4<<20; written += len(chunk) {
		if _, err := h.Write(chunk); err != nil {
			t.Fatal(err)
		}
		most = max(most, len(h.held))
	}
	if limit := len(endLine) + maxHeldDiagnostics; most > limit {
		t.Errorf("held %d bytes after the closing line, want at most %d", most, limit)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("4 MiB of diagnostics took %v, want linear time", took)
	}

	marker := types.RecorderStdoutLine + "\n"
	endless := marker + "out\n" + endLine + strings.Repeat(diag, (8<<20)/len(diag))
	var out strings.Builder
	if err := copyExecLog(&out, strings.NewReader(endless), true); !errors.Is(err, errRecorderCutShort) || out.String() != endless[len(marker):] {
		t.Fatalf("endless diagnostics: err %v, copied %d bytes, want errRecorderCutShort and all %d", err, out.Len(), len(endless)-len(marker))
	}

	later := marker + "out\n" + endLine + strings.Repeat(diag, (2*maxHeldDiagnostics)/len(diag)) + "more\n" + endLine + diag
	out.Reset()
	if err := copyExecLog(&out, iotest.OneByteReader(strings.NewReader(later)), true); err != nil || !strings.HasSuffix(out.String(), "more\n") || strings.Contains(out.String(), "more\n"+endLine) {
		t.Fatalf("a later closing line: err %v, ends %q", err, tail(out.String(), 40))
	}

	// A closing line inside the first one's window, and then more than the cap counted from the first: the copy ends at
	// the second.
	half := strings.Repeat(diag, (maxHeldDiagnostics*5/8)/len(diag))
	inside := marker + "out\n" + endLine + half + endLine + half
	for name, rd := range map[string]io.Reader{"whole": strings.NewReader(inside), "byte at a time": iotest.OneByteReader(strings.NewReader(inside))} {
		out.Reset()
		if err := copyExecLog(&out, rd, true); err != nil || out.String() != "out\n"+endLine+half {
			t.Fatalf("%s, a closing line inside the window: err %v, copied %d bytes, want %d", name, err, out.Len(), len("out\n"+endLine+half))
		}
	}
}

func tail(s string, n int) string {
	return s[max(0, len(s)-n):]
}

// A write error is the copy's result and nothing more is written to the writer that failed; a read error still copies
// what was held.
func TestCopyExecLog_WriteErrorIsNotFlushed(t *testing.T) {
	writeErr := errors.New("broken pipe")
	marker := types.RecorderStdoutLine + "\n"
	w := &failingWriter{err: writeErr, ok: 1}
	log := io.MultiReader(strings.NewReader(marker+"a\nwardyn-rec: term"), strings.NewReader("x\n"), &failingReader{errors.New("connection reset")})
	if err := copyExecLog(w, log, true); !errors.Is(err, writeErr) {
		t.Fatalf("copyExecLog = %v, want %v", err, writeErr)
	}
	if w.calls != 2 {
		t.Errorf("writer was written %d times, want 2: the one that worked and the one that failed", w.calls)
	}
}

// failingWriter fails every write after the first ok with err and counts them.
type failingWriter struct {
	err   error
	ok    int
	calls int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.calls++
	if f.calls > f.ok {
		return 0, f.err
	}
	return len(p), nil
}

// failingReader fails every read with err.
type failingReader struct{ err error }

func (f *failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestExecRecorded(t *testing.T) {
	pod := func(command ...string) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{EphemeralContainers: []corev1.EphemeralContainer{
			{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName, Command: command}},
		}}}
	}
	for name, tc := range map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"under the recorder":         {pod("wardyn-rec", "-cast-dir", "/tmp", "--", "agent-run"), true},
		"not under the recorder":     {pod("agent-run", "task"), false},
		"under the gate, recorded":   {pod(enforceCmd([]string{"wardyn-rec", "-cast-dir", "/tmp", "--", "agent-run"})...), true},
		"under the gate, unrecorded": {pod(enforceCmd([]string{"agent-run", "--", "wardyn-rec"})...), false},
		"no command":                 {pod(), false},
		"no exec container":          {&corev1.Pod{}, false},
	} {
		if got := execRecorded(tc.pod); got != tc.want {
			t.Errorf("%s: execRecorded = %v, want %v", name, got, tc.want)
		}
	}
}
