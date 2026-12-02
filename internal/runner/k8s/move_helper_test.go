// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// runPodOf is a run's agent pod as a create writes its placement: the class's RuntimeClass, when it has one, and the
// runner's placement.
func runPodOf(t *testing.T, d *Driver, runtimeClass string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	if runtimeClass != "" {
		pod.Spec.RuntimeClassName = &runtimeClass
	}
	if err := d.placeAgentPod(pod, runner.SandboxSpec{RunID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	return pod
}

func helperFor(d *Driver, run *corev1.Pod) *corev1.Pod {
	return d.moveHelperPod(moveHelper{ns: testNamespace, runID: uuid.New(), claims: []helperClaim{{claim: "c", target: runner.ScratchWorkPath}}, readOnly: true, run: run})
}

// admitted is pod as RuntimeClass admission leaves it.
func admitted(t *testing.T, d *Driver, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	got, err := d.runtimeClassAdmitted(context.Background(), pod)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A run on a tainted isolated pool gets its toleration and selector from its RuntimeClass. The helper that reads its
// claims takes the same RuntimeClass, so admission gives it the same pool, and it schedules where the claims are.
func TestMoveHelperPod_TakesTheRunsRuntimeClassAndPool(t *testing.T) {
	d, _, err := bootWith(t, Config{SandboxPlacement: placementJSON(t, Placement{NodeSelector: map[string]string{"zone": "a"}})}, schedClass("kata-sim", poolScheduling(), nil))
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	run := runPodOf(t, d, "kata-sim")
	helper := helperFor(d, run)
	if helper.Spec.RuntimeClassName == nil || *helper.Spec.RuntimeClassName != "kata-sim" {
		t.Fatalf("helper RuntimeClass = %v, want the run's kata-sim", helper.Spec.RuntimeClassName)
	}
	h, r := admitted(t, d, helper), admitted(t, d, run)
	if !reflect.DeepEqual(h.Spec.Tolerations, r.Spec.Tolerations) || !slices.Contains(h.Spec.Tolerations, isolatedToleration()) {
		t.Errorf("admitted helper tolerations = %v, want the run's %v, with the pool's", h.Spec.Tolerations, r.Spec.Tolerations)
	}
	if !reflect.DeepEqual(h.Spec.NodeSelector, r.Spec.NodeSelector) || h.Spec.NodeSelector["pool"] != "isolated" || h.Spec.NodeSelector["zone"] != "a" {
		t.Errorf("admitted helper selector = %v, want the run's %v", h.Spec.NodeSelector, r.Spec.NodeSelector)
	}
}

// A plain run (no RuntimeClass, the runner's placement) gives the helper it always had.
func TestMoveHelperPod_PlainRunUnchanged(t *testing.T) {
	placement := Placement{
		NodeSelector: map[string]string{"zone": "a"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "batch", Effect: corev1.TaintEffectNoSchedule}},
	}
	d, _ := newTestDriver(t, Config{SandboxPlacement: placementJSON(t, placement)})
	helper := helperFor(d, runPodOf(t, d, ""))
	want := &corev1.Pod{}
	d.placement.apply(want, uuid.New(), componentMoveHelper, nil)
	if helper.Spec.RuntimeClassName != nil {
		t.Errorf("helper RuntimeClass = %q, want none", *helper.Spec.RuntimeClassName)
	}
	if !reflect.DeepEqual(helper.Spec.NodeSelector, want.Spec.NodeSelector) || !reflect.DeepEqual(helper.Spec.Tolerations, want.Spec.Tolerations) ||
		!reflect.DeepEqual(helper.Spec.Affinity, want.Spec.Affinity) || helper.Spec.PriorityClassName != want.Spec.PriorityClassName {
		t.Errorf("helper placement = %v %v %v, want the runner's %v %v %v", helper.Spec.NodeSelector, helper.Spec.Tolerations, helper.Spec.Affinity,
			want.Spec.NodeSelector, want.Spec.Tolerations, want.Spec.Affinity)
	}
}

// The helper takes the run's tolerations, never the runner's: a runner whose placement now tolerates every taint gives
// a run made before that change a helper that tolerates only what the run does.
func TestMoveHelperPod_NoWiderTolerationThanTheRun(t *testing.T) {
	d, _, err := bootWith(t, Config{}, schedClass("kata-sim", poolScheduling(), nil))
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	run := runPodOf(t, d, "kata-sim")
	d.placement.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	helper := helperFor(d, run)
	if len(helper.Spec.Tolerations) != 0 {
		t.Errorf("helper tolerations = %v, want the run's none", helper.Spec.Tolerations)
	}
	h, r := admitted(t, d, helper), admitted(t, d, run)
	for _, tol := range h.Spec.Tolerations {
		if !slices.Contains(r.Spec.Tolerations, tol) {
			t.Errorf("admitted helper tolerates %v, which the run does not (%v)", tol, r.Spec.Tolerations)
		}
	}
}
