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
// container to its end without following, a running one followed; a pod that is
// gone is ErrSandboxGone, and a pod that never got the exec container has no
// output to read and no log read is made.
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
	}{
		{name: "a finished container is read to its end, not followed", shape: withExec(terminated), wantOut: "all of it\n", wantFollow: new(false)},
		{name: "a running container is followed", shape: withExec(running), wantOut: "all of it\n", wantFollow: new(true)},
		{name: "a container that never starts has no log", shape: withExec(neverStarts)},
		{name: "a pod with no exec container has no output", shape: func(*corev1.Pod) {}},
		{name: "a pod that is gone", deletePod: true, wantErr: runner.ErrSandboxGone},
		{name: "a recorded exec's log drops the recorder's line", shape: withExecCmd(terminated, "wardyn-rec", "--", "agent-run"), logBody: types.RecorderStdoutLine + "\nall of it\n", wantOut: "all of it\n", wantFollow: new(false)},
		{name: "a recorded exec without the recorder's line is incomplete", shape: withExecCmd(terminated, "wardyn-rec", "--", "agent-run"), wantOut: "all of it\n", wantErr: errRecorderNoStdout, wantFollow: new(false)},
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
			if len(opts) != 1 || opts[0].Container != execContainerName || opts[0].Follow != *tc.wantFollow || opts[0].SinceTime != nil || opts[0].TailLines != nil {
				t.Fatalf("log reads %+v, want one of the exec container from its start with Follow=%v", opts, *tc.wantFollow)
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

// TestCopyExecLog: a recorded exec's log opens with the recorder's line, which is dropped; one that does not is copied
// whole and answered errRecorderNoStdout; an unrecorded exec's log is copied as it is.
func TestCopyExecLog(t *testing.T) {
	marker := types.RecorderStdoutLine + "\n"
	readErr := errors.New("connection reset")
	for _, tc := range []struct {
		name     string
		log      io.Reader
		recorded bool
		wantOut  string
		wantErr  error
	}{
		{"unrecorded is copied as it is", strings.NewReader("a\nb\n"), false, "a\nb\n", nil},
		{"recorded drops the recorder's line", strings.NewReader(marker + "a\r\n"), true, "a\r\n", nil},
		{"recorded without the line is copied and incomplete", strings.NewReader("a\n"), true, "a\n", errRecorderNoStdout},
		{"recorded and empty is incomplete", strings.NewReader(""), true, "", errRecorderNoStdout},
		{"recorded line without its newline is copied and incomplete", strings.NewReader(types.RecorderStdoutLine), true, types.RecorderStdoutLine, errRecorderNoStdout},
		{"recorded long first line is copied whole and incomplete", strings.NewReader(strings.Repeat("x", 5000) + "\n"), true, strings.Repeat("x", 5000) + "\n", errRecorderNoStdout},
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
		"under the recorder":     {pod("wardyn-rec", "-cast-dir", "/tmp", "--", "agent-run"), true},
		"not under the recorder": {pod("agent-run", "task"), false},
		"no command":             {pod(), false},
		"no exec container":      {&corev1.Pod{}, false},
	} {
		if got := execRecorded(tc.pod); got != tc.want {
			t.Errorf("%s: execRecorded = %v, want %v", name, got, tc.want)
		}
	}
}

// The warning for a recorded exec with no recorder line blames the image only where the exec asked for the copy.
func TestNoStdoutWarning_BlamesTheImageOnlyWhenAsked(t *testing.T) {
	pod := func(env ...corev1.EnvVar) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{EphemeralContainers: []corev1.EphemeralContainer{
			{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName, Command: []string{"wardyn-rec"}, Env: env}},
		}}}
	}
	asked := noStdoutWarning(pod(corev1.EnvVar{Name: types.RecorderStdoutEnv, Value: "1"}))
	notAsked := noStdoutWarning(pod(corev1.EnvVar{Name: "OTHER", Value: "1"}))
	if !strings.Contains(asked, "agent image") || strings.Contains(notAsked, "agent image") || !strings.Contains(notAsked, "older server") {
		t.Fatalf("asked = %q, not asked = %q", asked, notAsked)
	}
}
