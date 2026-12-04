// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// markRecordingOnly labels ref's pod as a recording-only run's, as CreateSandbox stamps it.
func markRecordingOnly(t *testing.T, d *Driver, ref string) {
	t.Helper()
	pods := d.clientset.CoreV1().Pods(testNamespace)
	pod, err := pods.Get(context.Background(), ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Labels[labelRecordOutput] = string(types.RecordingOutputOnly)
	if _, err := pods.Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// execContainer is ref's agent exec container.
func execContainer(t *testing.T, d *Driver, ref string) corev1.EphemeralContainer {
	t.Helper()
	pod, err := d.clientset.CoreV1().Pods(testNamespace).Get(context.Background(), ref, metav1.GetOptions{})
	if err != nil || len(pod.Spec.EphemeralContainers) != 1 {
		t.Fatalf("pod %q: %v, %d ephemeral containers", ref, err, len(pod.Spec.EphemeralContainers))
	}
	return pod.Spec.EphemeralContainers[0]
}

// TestCreateSandbox_RecordingOnlyStampsThePod: a recording-only run's agent pod carries the mark every later exec
// reads, and one that would not be recorded is refused before anything is created.
func TestCreateSandbox_RecordingOnlyStampsThePod(t *testing.T) {
	d, cs := newTestDriver(t, Config{Record: true})
	installProxyIPReactor(t, cs, "10.244.0.7")
	installAgentRunningReactor(t, cs)
	spec := testSandboxSpec()
	spec.RecordingOnly = true
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Labels[labelRecord] != "true" || !recordingOnlyPod(pod) {
		t.Fatalf("agent pod labels = %v, want recorded and recording-only", pod.Labels)
	}

	off := false
	for _, tc := range []struct {
		name   string
		cfg    Config
		record *bool
	}{
		{"runner records nothing", Config{}, nil},
		{"run not recorded", Config{Record: true}, &off},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, tc.cfg)
			cs.ClearActions()
			spec := testSandboxSpec()
			spec.RecordingOnly, spec.Record = true, tc.record
			if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, errRecordingOnlyUnrecorded) {
				t.Fatalf("CreateSandbox = %v, want errRecordingOnlyUnrecorded", err)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() == "create" {
					t.Fatalf("created %s before the refusal", a.GetResource().Resource)
				}
			}
		})
	}
}

// TestExec_RecordingOnlyMakesNoCopy: a recording-only pod's exec asks wardyn-rec for no copy, overriding the "1" its
// main container's env (or image) holds, runs wardyn-rec with -recording-only, and never reads the log into the run's
// output. The mark is read from the pod, so a runner started after the pod (no state of its own) does the same.
func TestExec_RecordingOnlyMakesNoCopy(t *testing.T) {
	d, cs := newTestDriver(t, Config{Record: true})
	runID := uuid.New()
	ref := createAgentPodFixture(t, cs, runID, "wardyn/agent-claude:local", map[string]string{types.RecorderStdoutEnv: "1"})
	markRecordingOnly(t, d, ref)
	out := &drainSpyBuffer{}
	d.execOutputs.Store(ref, out)
	if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	ec := execContainer(t, d, ref)
	if len(ec.Command) < 2 || ec.Command[0] != "wardyn-rec" || ec.Command[1] != "-recording-only" {
		t.Errorf("command = %v, want wardyn-rec -recording-only first", ec.Command)
	}
	if last := ec.Env[len(ec.Env)-1]; last.Name != types.RecorderStdoutEnv || last.Value != "0" {
		t.Errorf("env = %v, want %s=0 last, so it wins over the inherited 1", ec.Env, types.RecorderStdoutEnv)
	}
	if begun, _, _ := out.counts(); begun != 0 || out.String() != "" {
		t.Errorf("log copy begun %d times with %q, want none", begun, out.String())
	}

	// Stream is unchanged: the same pod without the mark asks for the copy.
	ref2 := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	if _, err := d.Exec(context.Background(), ref2, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	ec = execContainer(t, d, ref2)
	if slices.Contains(ec.Command, "-recording-only") || ec.Env[len(ec.Env)-1].Value != "1" {
		t.Errorf("stream exec = %v, env %v; want no -recording-only and %s=1", ec.Command, ec.Env, types.RecorderStdoutEnv)
	}
}

// TestExec_RecordingOnlyUnrecordedIsRefused: a runner restarted with recording off would run the agent unwrapped,
// its stdout the container log itself, so a recording-only pod's exec is refused before any container is added.
func TestExec_RecordingOnlyUnrecordedIsRefused(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	markRecordingOnly(t, d, ref)
	if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); !errors.Is(err, errRecordingOnlyUnrecorded) {
		t.Fatalf("Exec = %v, want errRecordingOnlyUnrecorded", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), ref, metav1.GetOptions{})
	if err != nil || len(pod.Spec.EphemeralContainers) != 0 {
		t.Fatalf("pod after the refusal: %v, %d ephemeral containers", err, len(pod.Spec.EphemeralContainers))
	}
}

// TestRecoverOutput_RecordingOnlyIsNotAnEmptyRead: a recording-only pod's log holds none of the output, so recovery
// answers so rather than an empty, complete read.
func TestRecoverOutput_RecordingOnlyIsNotAnEmptyRead(t *testing.T) {
	d, cs := newTestDriver(t, Config{Record: true})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	markRecordingOnly(t, d, ref)
	out := &lockedBuffer{}
	if err := d.RecoverOutput(context.Background(), ref, out); !errors.Is(err, errRecordingOnlyOutput) || out.String() != "" {
		t.Fatalf("RecoverOutput = %v with %q, want errRecordingOnlyOutput and nothing", err, out.String())
	}
}

// TestClasses_RecordingOnlyFollowsTheRecorder: the substrate takes recording-only runs exactly when it records.
func TestClasses_RecordingOnlyFollowsTheRecorder(t *testing.T) {
	for _, record := range []bool{true, false} {
		d, _ := newTestDriver(t, Config{Record: record})
		cls, err := d.Classes(context.Background())
		if err != nil || cls.RecordingOnly != record {
			t.Errorf("Record=%v: Classes = RecordingOnly %v, %v", record, cls.RecordingOnly, err)
		}
	}
}
