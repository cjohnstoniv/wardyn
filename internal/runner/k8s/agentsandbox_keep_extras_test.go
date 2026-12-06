// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const extraTestContainer = "mcp"

// keptRigWithExtra is a kept run whose Sandbox template also holds the extra container extraTestContainer, ended and
// held again, with its proxy replaced. Once the pod is ungated, its main container reads Running and the extra reads
// extra.
func keptRigWithExtra(t *testing.T, extra corev1.ContainerState) keptRig {
	t.Helper()
	r := newKeptRig(t, nil)
	r.editSandbox(t, func(sb *unstructured.Unstructured) {
		cs, _, err := unstructured.NestedSlice(sb.Object, "spec", "podTemplate", "spec", "containers")
		if err != nil {
			t.Fatalf("read the Sandbox's containers: %v", err)
		}
		cs = append(cs, map[string]any{"name": extraTestContainer, "image": "registry.example/mcp@sha256:" + strings.Repeat("b", 64)})
		if err := unstructured.SetNestedSlice(sb.Object, cs, "spec", "podTemplate", "spec", "containers"); err != nil {
			t.Fatalf("set the Sandbox's containers: %v", err)
		}
	})
	r.end(t)
	r.holdPod(t, nil)
	reviver, ok := served(r.k.Driver).(runner.ProxyReviver)
	if !ok {
		t.Fatal("the keep-on substrate is not a ProxyReviver")
	}
	if err := reviver.ReplaceProxy(context.Background(), r.ref, replaceCfg); err != nil {
		t.Fatalf("ReplaceProxy: %v", err)
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	r.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.GetAction).GetName() != agentPodName(asRunID) {
			return false, nil, nil
		}
		obj, err := r.cs.Tracker().Get(podsGVR, testNamespace, agentPodName(asRunID))
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		if len(pod.Spec.SchedulingGates) == 0 {
			pod.Spec.NodeName, pod.Status.Phase = "node-1", corev1.PodRunning
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{
				{Name: mainContainerName, State: running},
				{Name: extraTestContainer, State: extra},
			}
		}
		return true, pod, nil
	})
	return r
}

func TestKeepStartSandboxWaitsForEveryContainer(t *testing.T) {
	r := keptRigWithExtra(t, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	if err := r.k.StartSandbox(context.Background(), r.ref); err != nil {
		t.Fatalf("StartSandbox with every container running: %v", err)
	}
}

func TestKeepStartSandboxNamesAnExtraThatFails(t *testing.T) {
	r := keptRigWithExtra(t, corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7, Message: "boom"}})
	for _, step := range []string{"the start that removes the gate", "a second start of the pod already ungated with its main container running"} {
		err := r.k.StartSandbox(context.Background(), r.ref)
		if err == nil || !strings.Contains(err.Error(), `extra container "`+extraTestContainer+`" never started`) || !strings.Contains(err.Error(), "exit code 7") {
			t.Fatalf("StartSandbox, %s = %v, want the extra container named with its exit code", step, err)
		}
	}
}
