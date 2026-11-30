// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A run with extra containers waits, with its EndpointSlice naming the proxy, for the proxy to be Ready before its
// agent pod exists: an extra container's command starts with the pod. A run without extras keeps the overlapped start
// (TestRunService_AgentCreatedBeforeTheProxyIsReady, TestRunService_ActionOrder).
func TestRunService_ExtrasWaitForTheProxyBeforeTheAgentPod(t *testing.T) {
	pending := proxyRead{ip: "10.244.0.7"}
	d, cs, spec, log := serverRun(t, Config{}, pending, pending, pending, readyAt7)
	installPodContainersReactor(t, cs, nil)
	spec.Resources = runner.Resources{CPUMillis: 1000, MemoryMiB: 1024}
	spec.Containers = twoExtras()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	created, ready, slice := log.index("agent-create"), log.index("proxy-ready-read"), log.index("slice-update")
	if created < 0 || ready < 0 || slice < 0 || ready > created || slice > created {
		t.Errorf("events = %v: the slice must name the proxy and the proxy read Ready before the agent pod is created", log.events)
	}
	want := []string{
		"create networkpolicies", "create networkpolicies", "create secrets", "create services", "create endpointslices",
		"create pods", "update endpointslices", "create pods",
	}
	if got := writes(cs); !slices.Equal(got, want) {
		t.Errorf("writes = %v\nwant %v", got, want)
	}
}

// The agent-sandbox backend keeps the same order: the Sandbox, whose controller makes the agent pod, is created only
// after the slice names the proxy and the proxy reads Ready.
func TestAgentSandbox_ExtrasWaitForTheProxyBeforeTheSandbox(t *testing.T) {
	d, cs, dyn := newSandboxRig(t, Config{SandboxPlacement: asPlacement}, controllerMaking(t, nil))
	pending := proxyRead{ip: "10.244.0.7"}
	log := scriptProxyReads(cs, asRunID, pending, pending, pending, readyAt7)
	dyn.PrependReactor("create", "sandboxes", func(clienttesting.Action) (bool, runtime.Object, error) {
		log.add("sandbox-create")
		return false, nil, nil
	})
	// The rig reports only the main container Running once ungated; the extras must run too.
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := a.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), agentPodNamePrefix) {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, ga.GetNamespace(), ga.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		if len(pod.Spec.SchedulingGates) == 0 && pod.Status.Phase == corev1.PodPending {
			pod.Spec.NodeName, pod.Status.Phase = "node-1", corev1.PodRunning
			pod.Status.ContainerStatuses = statusesAllRunning(pod, nil)
		}
		return true, pod, nil
	})
	spec := asSpec()
	spec.Resources.CPUMillis, spec.Resources.MemoryMiB = 1000, 1024
	spec.Containers = twoExtras()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	created, ready, slice := log.index("sandbox-create"), log.index("proxy-ready-read"), log.index("slice-update")
	if created < 0 || ready < 0 || slice < 0 || ready > created || slice > created {
		t.Errorf("events = %v: the slice must name the proxy and the proxy read Ready before the Sandbox is created", log.events)
	}
}
