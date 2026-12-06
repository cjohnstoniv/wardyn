// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
)

// A fresh watch (no resourceVersion) that replays a pod and is then told its resourceVersion expired is not a free
// restart: the replay moved the position on, but the watch asked for none, so it backs off before it opens again, and
// opens from "now".
func TestPodWatchFreshWatchExpiredAfterReplayBacksOff(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	w := withPodWatch(t, d, cs)
	watchers := fakeWatches(cs)
	w.start(testNamespace)
	fw := nextWatcher(t, watchers, time.Second)
	pod := managedPod("a")
	pod.ResourceVersion = "7"
	fw.Add(pod)
	fw.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410, Reason: metav1.StatusReasonExpired})
	time.Sleep(700 * time.Millisecond)
	if n := len(podActions(cs, "watch")); n != 1 {
		t.Errorf("pod Watch calls within 700ms of the 410 = %d, want 1 (backed off %s)", n, time.Second)
	}
	nextWatcher(t, watchers, 2*time.Second)
	acts := awaitPodActions(t, cs, "watch", 2, time.Second)
	if rv := watchRestrictions(t, acts[1]).ResourceVersion; rv != "" {
		t.Errorf("watch after the 410 resourceVersion = %q, want \"\" (restart from now)", rv)
	}
}

// With the agent-sandbox backend, a change of the Sandbox rings no pod bell, so a Wait on a live pod watch still reads
// again every execWaitPollInterval and returns soon after its Sandbox is deleted, not at the 30 s resync.
func TestExecWaitAgentSandboxReturnsSoonAfterTheSandboxIsDeleted(t *testing.T) {
	d, cs, dyn, ref := asAdmitted(t)
	w := withPodWatch(t, d, cs)
	changeAgentPod(t, cs, ref, func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodRunning
		p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName}}}
		p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name: execContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
	})
	fakeWatches(cs)
	w.start(testNamespace)
	for deadline := time.Now().Add(2 * time.Second); !w.nss[testNamespace].live.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the pod watch never went live")
		}
	}
	time.AfterFunc(200*time.Millisecond, func() {
		if err := dyn.Tracker().Delete(sandboxesGVR, testNamespace, ref); err != nil {
			t.Errorf("delete the Sandbox: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	begin := time.Now()
	code, err := d.Wait(ctx, ref)
	if err != nil || code != notFoundExitCode {
		t.Fatalf("Wait = %d, %v; want %d, nil, as for a gone pod", code, err, notFoundExitCode)
	}
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("Wait took %s after the Sandbox was deleted, want about %s (the pod watch's resync is %s)", took, execWaitPollInterval, podWatchLongResync)
	}
}

// The output follower retries a failed pod read once a second, whatever rings its bell: a burst of pod changes while
// reads fail must not use up its error budget (execWaitMaxProbeErrors, about a minute) faster than that.
func TestFollowExecOutputWakesDoNotSpendTheErrorBudget(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	w := withPodWatch(t, d, cs)
	var gets atomic.Int32
	var gone atomic.Bool
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "" {
			return false, nil, nil
		}
		gets.Add(1)
		if gone.Load() {
			return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), "agent")
		}
		return true, nil, apierrors.NewInternalError(context.DeadlineExceeded)
	})
	done := make(chan error, 1)
	go func() { done <- d.followExecOutput(testNamespace, "agent", io.Discard) }()
	for deadline := time.Now().Add(2 * time.Second); gets.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the follower never read the pod")
		}
	}
	nw := w.nss[testNamespace]
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		nw.ring(nil)
	}
	if n := gets.Load(); n > 3 {
		t.Errorf("pod reads in 1.5s of failed reads and a ring every 20ms = %d, want at most 3 (one a second)", n)
	}
	gone.Store(true)
	select {
	case err := <-done:
		if !errors.Is(err, errExecPodGone) {
			t.Errorf("followExecOutput = %v, want errExecPodGone", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the follower did not end once the pod read NotFound")
	}
}
