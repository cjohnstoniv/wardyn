// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// replacementReading makes the replacement proxy pod read ready with primary as its first address and podIPs as its list.
func replacementReading(cs *fake.Clientset, primary string, podIPs ...string) {
	created := false
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if pod, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && pod.Name == proxyPodName(asRunID) {
			created = true
		}
		return false, nil, nil
	})
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if !created || a.(clienttesting.GetAction).GetName() != proxyPodName(asRunID) {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, a.GetNamespace(), proxyPodName(asRunID))
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.Status.PodIP = primary
		for _, ip := range podIPs {
			pod.Status.PodIPs = append(pod.Status.PodIPs, corev1.PodIP{IP: ip})
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: proxyContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, Ready: true}}
		return true, pod, nil
	})
}

// A dual-stack replacement whose primary address is of the other family is wired by its address in the family of
// the run's EndpointSlice, which is fixed when the slice is made: the revive does not fail on the pod's first address.
func TestReplaceProxyWiresADualStackReplacementByTheSlicesFamily(t *testing.T) {
	t.Run("an address of the slice's family in the pod's list", func(t *testing.T) {
		k, cs, _, ref := keptRun(t)
		replacementReading(cs, "fd00::9", "fd00::9", "10.244.0.9")
		if err := k.ReplaceProxy(context.Background(), ref, replaceCfg); err != nil {
			t.Fatalf("ReplaceProxy: %v", err)
		}
		if got := sliceIPs(keepSlice(t, cs, asRunID)); !slices.Equal(got, []string{"10.244.0.9"}) {
			t.Errorf("endpoints after the replace = %v, want the pod's IPv4 address 10.244.0.9", got)
		}
	})
	t.Run("no address of the slice's family", func(t *testing.T) {
		k, cs, _, ref := keptRun(t)
		replacementReading(cs, "fd00::9", "fd00::9")
		err := k.ReplaceProxy(context.Background(), ref, replaceCfg)
		if err == nil || !errors.Is(err, runner.ErrProxyReplaceFailed) || !strings.Contains(err.Error(), "not of the IPv4 family") {
			t.Fatalf("ReplaceProxy = %v, want ErrProxyReplaceFailed naming the family", err)
		}
	})
}
